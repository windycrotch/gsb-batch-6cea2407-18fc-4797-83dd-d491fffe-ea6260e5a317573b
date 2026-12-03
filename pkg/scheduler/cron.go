package scheduler

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/etl"
)

type Scheduler struct {
	cfg      *config.Config
	pipeline *etl.Pipeline
	cron     *cron.Cron
}

func NewScheduler(cfg *config.Config, pipeline *etl.Pipeline) *Scheduler {
	return &Scheduler{
		cfg:      cfg,
		pipeline: pipeline,
		cron:     cron.New(),
	}
}

// Start runs the cron daemon and blocks until SIGINT/SIGTERM. On a signal it
// asks the currently running pipeline (if any) to stop claiming new files
// and lets already-claimed files reach a terminal outcome before returning —
// the caller (main) then releases resources. Returning from Start does not
// itself kill an in-flight run: RequestStop is cooperative, and the run
// finishes settling its files before Start returns control.
func (s *Scheduler) Start() error {
	log.Printf("[Scheduler] Configurando agendador diário com expressão cron: '%s'", s.cfg.CronSchedule)

	_, err := s.cron.AddFunc(s.cfg.CronSchedule, func() {
		log.Println("[Scheduler] Executando rotina diária agendada da Receita Federal...")
		if err := s.pipeline.Run(); err != nil {
			log.Printf("[Scheduler] ERRO na rotina agendada: %v", err)
		}
	})
	if err != nil {
		return err
	}

	s.cron.Start()
	log.Println("[Scheduler] Agendador iniciado com sucesso. Aguardando próximas execuções...")

	// Listen for interrupt signals to shutdown gracefully.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("[Scheduler] Sinal de encerramento recebido. Parando agendador e aguardando a execução em andamento terminar...")
	// Stop scheduling new ticks first, then ask the in-flight run to stop
	// claiming new files and settle the ones it already owns.
	s.cron.Stop()

	// Wait for the running pipeline (if any) to release its lock. The run
	// observes the stop request and returns once its current files reach a
	// terminal outcome. A bounded wait keeps shutdown from hanging on an
	// operation that ignores cancellation; the DB claims guarantee the
	// unfinished files are recovered on the next boot even if we exit before
	// the run returns.
	s.pipeline.RequestStop()
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	s.pipeline.WaitForIdle(waitCtx)
	cancel()

	log.Println("[Scheduler] Encerramento concluído.")
	return nil
}
