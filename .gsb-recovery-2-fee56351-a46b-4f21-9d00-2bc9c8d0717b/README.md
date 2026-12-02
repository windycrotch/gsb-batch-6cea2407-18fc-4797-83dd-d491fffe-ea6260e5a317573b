<div align="center">

# CrabXL for Python

**Read, write and edit Excel XLSX files in Python, with a Rust core.**

[![crabxl on PyPI](https://img.shields.io/pypi/v/crabxl?label=crabxl)](https://pypi.org/project/crabxl/)
[![crabxl-openpyxl on PyPI](https://img.shields.io/pypi/v/crabxl-openpyxl?label=crabxl-openpyxl)](https://pypi.org/project/crabxl-openpyxl/)
[![CI](https://github.com/crabxl/crabxl-python/actions/workflows/python.yml/badge.svg)](https://github.com/crabxl/crabxl-python/actions/workflows/python.yml)
[![License](https://img.shields.io/github/license/crabxl/crabxl-python)](LICENSE)

[Documentation](https://docs.crabxl.com/docs/python) · [Rust engine](https://github.com/crabxl/crabxl) · [Report an issue](https://github.com/crabxl/crabxl-python/issues)

</div>

## Packages

This repository holds two Python packages over the
[CrabXL Rust core](https://github.com/crabxl/crabxl), which does the work, so
they are fast and use little memory:

| Package | For | Python |
|---|---|---|
| [crabxl](packages/crabxl) | New code: a typed API with lossless saves and streaming. | 3.13+ |
| [crabxl-openpyxl](packages/crabxl-openpyxl) | openpyxl code: the openpyxl 3.1.5 API, a drop-in replacement. | 3.9+ |

Both use the native module of a third package,
[crabxl-bindings](packages/crabxl-bindings). It has wheels for CPython 3.9–3.15
on Linux x86_64/ARM64, Windows x86_64, and macOS Intel/Apple Silicon.

The API of crabxl-openpyxl is the public API of openpyxl 3.1.5, and it stays the same in every
release, also before version 1.0, because your code depends on it.
The native crabxl API can change in a minor version before 1.0.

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

## Installation

```sh
pip install crabxl                # the typed API
pip install crabxl-openpyxl       # the openpyxl interface
pip install "crabxl[openpyxl]"    # both, with crabxl.openpyxl
```

## Usage

```python
import crabxl as xl

with xl.Workbook() as book:
    sheet = book.worksheets.add("Sales")
    sheet.append(["Region", "Q1", "Q2", "Total"])
    sheet.append(["North", 120.5, 98, xl.Formula("B2+C2")])
    book.save("sales.xlsx")
```

```python
import crabxl_openpyxl as openpyxl  # or: import crabxl.openpyxl as openpyxl

book = openpyxl.load_workbook("input.xlsx")
book.active["A1"] = "Updated"
book.save("output.xlsx")
```

See the package READMEs for more: [crabxl](packages/crabxl/README.md) and
[crabxl-openpyxl](packages/crabxl-openpyxl/README.md).

## Documentation

- [Documentation](docs/index.md): workbooks, values, styles, streaming and errors
- [openpyxl interface](docs/openpyxl/index.md), with a
  [guide](docs/openpyxl/guide/tutorial.md) adapted from the openpyxl documentation
- [Migration from openpyxl](docs/openpyxl/migration.md)
- [Compatibility](docs/openpyxl/compatibility.md): the openpyxl test suite results
- Changelogs: [crabxl](packages/crabxl/CHANGELOG.md),
  [crabxl-openpyxl](packages/crabxl-openpyxl/CHANGELOG.md),
  [crabxl-bindings](packages/crabxl-bindings/CHANGELOG.md)

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) before you open a pull request. Report
security problems as described in [SECURITY.md](SECURITY.md).

## License

Distributed under the [MIT License](LICENSE). Third-party notices and test
provenance are listed in [third_party](third_party).
