---
title: openpyxl interface
description: Install crabxl-openpyxl and use it as a drop-in replacement for openpyxl.
---

The crabxl-openpyxl package gives you the openpyxl 3.1.5 API. The Rust core
reads, writes and edits the XLSX files. It is faster and uses less memory than
openpyxl.

## Install

```sh
pip install crabxl-openpyxl
```

It supports CPython 3.9 and newer. To use it with the [native API](../index.md),
on Python 3.13 or newer, install both:

```sh
pip install "crabxl[openpyxl]"
```

Then `crabxl.openpyxl` is the same module as `crabxl_openpyxl`, and
`import crabxl.openpyxl as openpyxl` also works.

The API is the public API of openpyxl 3.1.5, and it stays the same in every
release, also before version 1.0, because your code depends on it.

## Speed and memory

Peak memory and time:

| 10,000 rows, same code | openpyxl | crabxl-openpyxl |
|---|---:|---:|
| Read | 73 MiB, 1.53 s | 34 MiB, 0.39 s |
| Write | 68 MiB, 1.60 s | 34 MiB, 0.43 s |
| Edit | 82 MiB, 2.58 s | 31 MiB, 0.66 s |

On a real file of 1,000,001 rows (210 MiB), the read-only mode peaks at 165 MiB
and takes 13.9 s; fastexcel needs 2,659 MiB and 17.2 s, and WolfXL 802 MiB and
22.1 s. See the [benchmarks](https://crabxl.com/benchmarks/) and the
[comparison](https://crabxl.com/compare/).

## Use

Import `crabxl_openpyxl` in place of `openpyxl`. The calls are the same.

```python
import crabxl_openpyxl as openpyxl

book = openpyxl.load_workbook("input.xlsx")
book.active["A1"] = "Updated"
book.save("output.xlsx")
book.close()
```

This interface follows openpyxl's behavior, also where the native `crabxl`
API differs. For example, it moves only cells when you insert rows, it saves
without content it cannot model, and text that starts with `=` becomes a
formula. Use the [native API](../index.md) for new code.

## Next steps

- [Quick start](quick-start.md): create, read and edit a workbook.
- [Migration from openpyxl](migration.md): what is the same and what is
  different.
- [Supported features](support.md): the features that CrabXL can read, create
  and edit.

The user guide is adapted from the
[openpyxl 3.1.5 documentation](https://openpyxl.readthedocs.io/en/3.1/) (MIT
license).
