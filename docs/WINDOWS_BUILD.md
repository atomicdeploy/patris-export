# Building pxlib for Windows

This document explains how to build the pxlib library for Windows, which is required for the Windows build of patris-export.

## CI/CD Builds

The project includes two automated Windows build workflows, both using MinGW:

1. **Windows MinGW Build** (`.github/workflows/build-windows.yml`) - Builds on Windows runners using MinGW installed via chocolatey
2. **Windows MinGW Cross-compile Build** (`.github/workflows/build.yml`) - Cross-compiles from Linux to Windows using MinGW cross-compiler

Both workflows automatically include Windows resource files with version information for both the executable and the pxlib DLL.

## Using Pre-built DLL (Recommended)

Download the pre-built pxlib DLL from the official pxlib repository releases:

https://github.com/steinm/pxlib

The CI/CD builds in that repository produce Windows DLLs that can be used directly.

## Building from Source on Windows

### Prerequisites
- CMake 3.12 or later
- Visual Studio 2019 or later (or MinGW-w64)
- Go 1.25 or later (Go's automatic toolchain selection can download the
  required toolchain when `GOTOOLCHAIN=auto` is enabled)

### Build Steps

1. Clone the pxlib repository:
```bash
git clone https://github.com/steinm/pxlib.git
cd pxlib
```

2. Build using CMake:
```bash
mkdir build
cd build
cmake .. -DCMAKE_BUILD_TYPE=Release
cmake --build . --config Release
```

3. The resulting DLL will be in `build/Release/pxlib.dll`

4. Build patris-export with version information:
```bash
cd /path/to/patris-export

# The resource file will be automatically included if windres is available
go build -o patris-export.exe ./cmd/patris-export
```

## MinGW Cross-Compilation from Linux

For cross-compiling from Linux to Windows using MinGW, you'll need:

1. MinGW-w64 cross-compiler
2. pxlib built for Windows (DLL and headers)

### Steps:

1. Install MinGW-w64:
```bash
sudo apt-get install mingw-w64 mingw-w64-tools
```

2. Build pxlib with MinGW (automated by the build workflow):
```bash
git clone https://github.com/steinm/pxlib.git
cd pxlib

# pxlib includes its own version information resource file (pxlib.rc.in)

mkdir build-mingw
cd build-mingw
cmake .. -DCMAKE_TOOLCHAIN_FILE=../cmake/mingw-w64-x86_64.cmake -DCMAKE_BUILD_TYPE=Release
cmake --build . --config Release
```

3. Place the resulting library files where your Go build can find them:
```bash
# Copy headers
sudo cp ../include/*.h /usr/x86_64-w64-mingw32/include/

# Copy library
sudo cp libpx.dll.a /usr/x86_64-w64-mingw32/lib/
sudo cp px.dll /usr/x86_64-w64-mingw32/bin/
```

4. Build patris-export with version information:
```bash
cd /path/to/patris-export

# Use the Makefile which automatically compiles resource files
make build-windows
```

## Windows Version Information

Windows executables and DLLs include embedded version information via resource (.rc) files:

- `cmd/patris-export/patris-export.rc` - Generated dynamically from repository metadata
  - Version extracted from git tags
  - Company name from repository owner
  - Description from GitHub repository description
  - Copyright year automatically updated to current year
  - Run `scripts/generate-version-rc.sh` to regenerate
- pxlib uses its own upstream version information from `pxlib.rc.in`

These are automatically compiled and embedded during the build process. To manually compile resource files:

```bash
# Generate the version resource file
./scripts/generate-version-rc.sh cmd/patris-export/patris-export.rc

# For MinGW cross-compilation on Linux
./scripts/compile-resources.sh

# Or manually with windres
x86_64-w64-mingw32-windres -i cmd/patris-export/patris-export.rc \
  -o cmd/patris-export/patris-export_windows_amd64.syso -O coff --target=pe-x86-64
```

The version information will appear in the Windows file properties dialog.

## Using in patris-export

Once you have pxlib, select one of the three supported native backends. The
runtime-dynamic backend remains the default; direct CGO shared and static
linking are opt-in build variants:

### On Windows:
```powershell
.\scripts\windows\Build-LocalWindows.ps1 -PxlibBackend dynamic
.\scripts\windows\Build-LocalWindows.ps1 -PxlibBackend cgo -SkipPromote
.\scripts\windows\Build-LocalWindows.ps1 -PxlibBackend cgo-static -SkipPromote
```

### Cross-compile from Linux:
```bash
./build.sh --target windows-cross --pxlib-backend dynamic
./build.sh --target windows-cross --pxlib-backend cgo
./build.sh --target windows-cross --pxlib-backend cgo-static
```

Keep `libpxlib.dll` in the same directory as the patris-export executable for
`.db` reading on Windows. The executable no longer imports pxlib at process
startup, so commands such as `--version` and `help` still run if the DLL is
missing. A foreground `.db` read reports a Patris Export native-runtime error
and, by default, shows a Windows TaskDialog-style message with the checked
paths. Set `PATRIS_EXPORT_NO_TASKDIALOG=1` for scripts or services that must
never show a modal dialog.

The `cgo` build imports pxlib normally at process start. The `cgo-static` build
uses `libpxlib_static.a`, generated by the source-build helpers from the same
pinned upstream pxlib commit, and does not package `libpxlib.dll`. MinGW runtime
DLLs may still be required because the application itself uses CGO. For the
complete backend contract and verification commands, see
[Native pxlib backends](NATIVE-PXLIB-BACKENDS.md).
## Local startup diagnostics

For an explicitly approved isolated test or monitored cut, `patris-export
serve --startup-diagnostic` emits JSON lines with `kind: "patris-startup"`
to stderr. A trace line contains only a fixed stage, state, and optional
closed error class and OS error number. It doesn't include the original
error text, paths, configuration values, command arguments, or credentials.
Ordinary error presentation is unchanged when this flag is omitted.

Use the last completed stage plus the first failed stage to distinguish
config load/config persist, character mapping, server construction, file
watch, and transport serving. `http_serve: begin` is **not** a readiness
receipt: verify the exact owned listener separately. The flag does not
isolate or disable delivery itself; use explicitly safe inputs for an
offline probe. Continue to treat all **non-trace** stdout/stderr as private
when collecting an operational receipt.

The managed Windows launcher recognizes the same flag in `ExtraArgs` and
keeps only matching trace lines in a unique `*.startup-*.jsonl` file next
to the launcher process state. It drains both child streams without
keeping non-trace output. The receipt is bounded and does not authorize
replay, rollback or any change to capture/delivery flags.
