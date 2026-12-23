# Contributing to `aero-android`

Thank you for your interest in contributing to `aero-android`!

## Development Workflow

```bash
# Run full race detector test suite
go test -race -count=1 ./...

# Build zero-CGO single binary
make build

# Rebuild embedded zero-install aero-u2.dex (requires Android SDK build-tools)
make build-u2

# Cross-compile all 6 platforms (darwin/linux/windows × arm64/amd64)
make cross-build
```

Please keep all Go packages strictly **zero-CGO** (`CGO_ENABLED=0` must continue passing across `darwin`, `linux`, and `windows`).

## Contributor License Agreement (CLA)

`aero-android` is open-sourced under **GNU AGPLv3** and also offered under commercial dual-licensing (including integration into [AeroTest](https://github.com/yingshuaichen/aerotest)).

By submitting a Pull Request or patch to this repository, you agree that:

1. You own or have the legal right to submit the contributed code.
2. You grant the project maintainers a perpetual, worldwide, non-exclusive, royalty-free, irrevocable copyright and patent license to reproduce, modify, distribute, and sublicense your contribution under **AGPLv3** as well as commercial dual-license agreements.
3. Your contribution remains publicly available in `aero-android` under AGPLv3.
