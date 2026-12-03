package stages

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bgpfix/bgpfix/bmp"

	"github.com/bgpfix/bgpipe/core"
	"github.com/bgpfix/bgpipe/pkg/extio"
	"github.com/dsnet/compress/bzip2"
	"github.com/klauspost/compress/zstd"
	"github.com/valyala/bytebufferpool"
)

type Write struct {
	*core.StageBase
	eio *extio.Extio

	fpath string
	flags int

	every    time.Duration
	timefmt  string
	compress string

	fh  *os.File       // current file handle
	wr  io.WriteCloser // current writer, can be gzip.Writer
	n   int64          // number of bytes written to the current file
	tmp string         // if fh is our .tmp file: its final path

	// rotWg tracks detached close/publish goroutines for files rotated by
	// --every. Run's final cleanup waits for them so every rotated file is
	// fully closed and renamed before the stage is considered stopped.
	rotWg sync.WaitGroup

	// stopOnce guards OutputClose (channel close + callback blackhole),
	// making Stop() safe against duplicate calls.
	stopOnce sync.Once
}

var (
	reTimeFmt = regexp.MustCompile(`\$\{([^}]+)\}`)
)

func NewWrite(parent *core.StageBase) core.Stage {
	s := &Write{StageBase: parent}

	o := &s.Options
	o.Bidir = true
	o.Descr = "write messages to file"
	o.FilterIn = true
	o.Args = []string{"path"}

	s.eio = extio.NewExtio(parent, extio.MODE_WRITE|extio.MODE_COPY, true)
	f := s.Options.Flags
	f.Bool("append", false, "append to file if already exists")
	f.Bool("create", false, "file must not already exist")
	f.String("compress", "auto", "compress the output (bzip2/gz/zstd/none/auto)")
	f.Duration("every", 0, "start new file every time interval")
	f.String("time-format", "20060102.1504", "time format to replace $TIME in paths")
	return s
}

func (s *Write) Attach() error {
	k := s.K

	s.fpath = k.String("path")
	if len(s.fpath) == 0 {
		return errors.New("path must be set")
	}
	// NB: use path/filepath, not path: the target is a local OS path, and
	// on Windows t.TempDir()/argv carry backslashes that path would treat
	// as ordinary characters (breaking CreateTemp's pattern check).
	s.fpath = filepath.Clean(s.fpath)
	s.flags = os.O_CREATE | os.O_WRONLY

	if k.Bool("append") {
		s.flags |= os.O_APPEND
	} else if k.Bool("create") {
		s.flags |= os.O_EXCL
	} else {
		s.flags |= os.O_TRUNC
	}

	s.every = k.Duration("every")
	if s.every != 0 && s.every < time.Minute {
		return fmt.Errorf("--every must be at least 60s")
	}

	s.timefmt = k.String("time-format")
	if pt := s.pathTime(s.fpath, time.Now()); pt == "" {
		return fmt.Errorf("file path %s: could not resolve time placeholders", s.fpath)
	} else if pt == s.fpath && s.every != 0 {
		return fmt.Errorf("file path %s: $TIME or ${format} must be used with --every", s.fpath)
	}

	switch strings.ToLower(k.String("compress")) {
	case "none", "", "false":
		break // no compression
	case "bzip2", "bzip", "bz2", "bz":
		s.compress = ".bz2"
	case "gz", "gzip":
		s.compress = ".gz"
	case "zstd", "zst", "zstandard":
		s.compress = ".zstd"
	case "auto":
		switch filepath.Ext(s.fpath) {
		case ".bz2":
			s.compress = ".bz2"
		case ".gz":
			s.compress = ".gz"
		case ".zstd", ".zst":
			s.compress = ".zstd"
		}
	default:
		return fmt.Errorf("--compress '%s': invalid value", k.String("compress"))
	}

	// need to detect the data format?
	if s.eio.DetectNeeded() {
		if s.fpath == "-" {
			s.K.Set("format", "json") // stdout defaults to JSON
		} else if !s.eio.DetectPath(s.fpath) {
			return fmt.Errorf("could not detect target data format")
		}
	}

	return s.eio.Attach()
}

// pathTime replaces all time format placeholders with formatted time t.
// Returns empty string on any error.
func (s *Write) pathTime(path string, t time.Time) string {
	// replace $TIME?
	if strings.Contains(s.fpath, `$TIME`) {
		if s.timefmt == "" {
			return ""
		} else if str := t.Format(s.timefmt); str != "" {
			path = strings.ReplaceAll(path, `$TIME`, str)
		} else {
			return ""
		}
	}

	// replace ${format} placeholders
	err := false
	path = reTimeFmt.ReplaceAllStringFunc(path, func(m string) string {
		if str := t.Format(m[2 : len(m)-1]); str != "" {
			return str
		} else {
			err = true // error in time format
			return m   // leave the placeholder
		}
	})

	// if there was any error in time format, return empty string
	if err {
		return ""
	} else {
		return path
	}
}

func (s *Write) Prepare() error {
	return s.openFile()
}

// openFile opens the target file if needed
func (s *Write) openFile() error {
	// already open?
	if s.fh != nil {
		return nil
	} else { // reset state
		s.fh = nil
		s.wr = nil
		s.n = 0
		s.tmp = ""
	}

	// write to stdout?
	if s.fpath == "-" {
		s.fh = os.Stdout
	} else {
		// get target file path
		target := s.fpath
		if hasTimePlaceholder(s.fpath) {
			t := time.Now().UTC()
			if s.every > 0 {
				t = t.Truncate(s.every)
			}
			target = s.pathTime(s.fpath, t)
		}

		// create parent directories if they don't exist
		fdir := filepath.Dir(target)
		if err := os.MkdirAll(fdir, 0755); err != nil {
			return fmt.Errorf("failed to create directories for %s: %w", target, err)
		}

		// write to a unique .tmp and rename on close, unless appending, creating,
		// or the target is not a regular file (eg. /dev/null or a FIFO)
		// NB: unique, so a restart never truncates the .tmp of a crashed run
		var fh *os.File
		var err error
		if fi, serr := os.Stat(target); s.flags&(os.O_APPEND|os.O_EXCL) != 0 || (serr == nil && !fi.Mode().IsRegular()) {
			fh, err = os.OpenFile(target, s.flags, 0644)
		} else if fh, err = os.CreateTemp(fdir, filepath.Base(target)+".*.tmp"); err == nil {
			fh.Chmod(0644)
			s.tmp = target
		}
		if err != nil {
			return err
		}
		s.Debug().Msgf("%s: opened", fh.Name())
		s.fh = fh
	}
	fh := s.fh

	// transparent compress?
	switch s.compress {
	case ".bz2":
		w, err := bzip2.NewWriter(fh, nil)
		if err != nil {
			return fmt.Errorf("failed to create bzip2 writer: %w", err)
		}
		s.wr = w
	case ".gz":
		s.wr = gzip.NewWriter(fh)
	case ".zstd":
		w, err := zstd.NewWriter(fh)
		if err != nil {
			return fmt.Errorf("failed to create zstd writer: %w", err)
		}
		s.wr = w
	default:
		s.wr = fh // no compression
	}

	return nil
}

func (s *Write) closeFile(wr io.WriteCloser, fh *os.File, n int64, tmp string) {
	if wr == nil || fh == nil {
		return // nothing to close
	}

	// stdout: just flush the compressor, if any
	if fh == os.Stdout {
		if wr != fh {
			wr.Close()
		}
		return
	}

	// NB: only ever remove or rename our own .tmp file
	fpath := fh.Name()
	if n == 0 && tmp != "" {
		s.Debug().Msgf("%s: removing empty file", fpath)
		os.Remove(fpath)
	} else {
		s.Debug().Msgf("%s: wrote %d bytes", fpath, n)
	}

	if err := wr.Close(); err != nil {
		s.Warn().Err(err).Msgf("%s: writer close error", fh.Name())
	}
	if wr != fh {
		if err := fh.Close(); err != nil {
			s.Warn().Err(err).Msgf("%s: file close error", fh.Name())
		}
	}

	if n != 0 && tmp != "" {
		// publish the file by renaming to the target name
		// NB: time-based paths must not overwrite eg. the file of a previous run
		var err error
		if hasTimePlaceholder(s.fpath) {
			tmp, err = publishNew(fpath, tmp)
		} else {
			err = os.Rename(fpath, tmp)
		}
		if err != nil {
			s.Warn().Err(err).Msgf("%s: rename error", fh.Name())
		} else {
			s.Debug().Msgf("%s: published", tmp)
		}
	}
}

// hasTimePlaceholder returns true if p has a $TIME or ${format} placeholder.
func hasTimePlaceholder(p string) bool {
	return strings.Contains(p, "$TIME") || reTimeFmt.MatchString(p)
}

// publishNew renames src to dst, or to dst with a counter if dst exists
// (eg. "a.json.gz" -> "a.1.json.gz"). Returns the final path.
func publishNew(src, dst string) (string, error) {
	// split dst into base + format extension + compression extension
	base, cext := dst, ""
	switch e := filepath.Ext(base); e {
	case ".gz", ".bz2", ".zst", ".zstd":
		base, cext = base[:len(base)-len(e)], e
	}
	fext := filepath.Ext(base)
	if _, err := strconv.Atoi(strings.TrimPrefix(fext, ".")); err == nil {
		fext = "" // NB: not a format, but eg. the end of $TIME
	}
	base = base[:len(base)-len(fext)]

	target := dst
	for i := 1; ; i++ {
		if _, err := os.Lstat(target); err != nil {
			return target, os.Rename(src, target)
		}
		target = fmt.Sprintf("%s.%d%s%s", base, i, fext, cext)
	}
}

func (s *Write) Run() error {
	// NB: writes are buffered, and flushed at least every 100ms
	bw := bufio.NewWriterSize(s.wr, 64*1024) // NB: s.wr opened in Prepare()
	flush := time.NewTicker(100 * time.Millisecond)
	defer flush.Stop()

	// Finalization runs exactly once when Run returns, on the Run goroutine:
	// flush the user-space buffer, close the compressor/file and publish the
	// temp file by rename. We then wait for --every rotation closers so that
	// files rotated just before shutdown are published too. This is the single
	// place the current file handle is closed; no other goroutine writes it.
	defer func() {
		_ = bw.Flush()
		s.closeFile(s.wr, s.fh, s.n, s.tmp)
		s.rotWg.Wait()
	}()

	eio := s.eio

	var reload <-chan time.Time
	first_run := true
	if s.every != 0 {
		t := time.Now().Truncate(s.every).Add(s.every)
		reload = time.After(time.Until(t))
	}

	// NB: a BMP file must be a whole session: repeat Initiation and Peer Ups in each new file
	var bmphdr []byte
	isbmp := eio.IsBMP()

	// writeBuf writes one output buffer to the target file
	writeBuf := func(bb *bytebufferpool.ByteBuffer) error {
		// open the target file if needed
		if s.fh == nil {
			if err := s.openFile(); err != nil {
				return err
			}
			bw.Reset(s.wr)
			n, _ := bw.Write(bmphdr)
			s.n += int64(n)
		}

		// remember the BMP session headers (NB: one message per buffer)
		if isbmp && len(bb.B) > bmp.HEADLEN {
			if t := bmp.MsgType(bb.B[5]); t == bmp.MSG_INITIATION || t == bmp.MSG_PEER_UP {
				bmphdr = append(bmphdr, bb.B...)
			}
		}

		// write to file
		n, err := bw.Write(bb.B)
		s.n += int64(n)
		eio.Put(bb)
		return err
	}

	// drainQueued writes all buffers currently waiting on eio.Output without
	// blocking. Used by the context-cancel fallback; the coordinated shutdown
	// closes eio.Output via Stop(), which makes the main loop drain the
	// channel to the last buffered buffer and then return via !ok.
	drainQueued := func() error {
		for {
			select {
			case bb, ok := <-eio.Output:
				if !ok {
					return nil
				}
				if err := writeBuf(bb); err != nil {
					return err
				}
			default:
				return context.Cause(s.Ctx)
			}
		}
	}

	for {
		select {
		case bb, ok := <-eio.Output:
			if !ok {
				// Output closed by Stop(): every buffered buffer is still
				// delivered above (closed-channel receives return queued
				// values first), so returning here triggers the deferred
				// flush + atomic publish of the complete file.
				return nil
			}
			if err := writeBuf(bb); err != nil {
				return err
			}

		case <-flush.C:
			if err := bw.Flush(); err != nil {
				return err
			}

		case <-reload:
			// close and publish the current file in a tracked goroutine, so
			// Run's final cleanup can wait for it
			if err := bw.Flush(); err != nil {
				return err
			}
			oldWr, oldFh, oldN, oldTmp := s.wr, s.fh, s.n, s.tmp
			s.rotWg.Add(1)
			go func() {
				defer s.rotWg.Done()
				s.closeFile(oldWr, oldFh, oldN, oldTmp)
			}()

			// signal that we need to open a new file
			s.fh = nil

			// change to periodic ticks from here on?
			if first_run {
				first_run = false
				reload = time.Tick(s.every)
			}

		case <-s.Ctx.Done():
			// NB: in the coordinated shutdown Stop() closes eio.Output and
			// the !ok branch above handles the drain. This branch is a
			// fallback for a context cancelled without Stop() (eg. a fatal
			// root-context cancel): sweep already-queued buffers so they are
			// not lost, then let the deferred close/publish the file.
			return drainQueued()
		}
	}
}

func (s *Write) Stop() error {
	// Close the output channel and blackhole our callback exactly once;
	// Run then drains the remaining buffers and publishes the file.
	s.stopOnce.Do(func() {
		s.eio.OutputClose()
	})
	return nil
}
