# hvmc — Hyper-V Memory Coordinator

hvmc hands out RAM on a Hyper-V host as *memory leases*. A coordinator running in
Kubernetes keeps one ledger for every VM on the host, grows Windows VMs before a
workload starts, and makes requests wait when the host has no memory left. Pods ask
for memory with a single extended resource; clients outside Kubernetes use an HTTP
API. Small native agents on the Hyper-V host and in each managed VM do the actual
work.

**Status:** under construction — nothing is usable yet.

- Design: [docs/DESIGN.md](docs/DESIGN.md)
- License: [MIT](LICENSE)

## Development

Requires Go (the toolchain is downloaded automatically from `go.mod`) and
[Task](https://taskfile.dev/installation/) 3. CI uses Task 3.54.0. Every other
tool is pinned in `tools/go.mod` and runs through `go tool`.

```sh
task --list          # list tasks
task ci              # what the Test Go workflow runs: generate, lint, tests (downloads envtest into .envtest/), chart
task test lint       # unit and envtest tests; golangci-lint and buf lint
task fix             # tidy modules, golangci-lint fixes and formatting, regenerate
task generate        # deepcopy, CRDs (config/crd/bases, charts/hvmc) and gRPC code
task helm-lint       # helm lint + golden tests of charts/hvmc (task helm-golden rewrites them)
task ct-lint         # chart-testing lint; needs python3 for yamllint and yamale
task build           # bin/hvmc
```

The Windows MSI (`packaging/msi`) is built with WiX through the .NET SDK, on Windows:

```powershell
go build -o hvmc.exe ./cmd/hvmc
dotnet build packaging/msi/hvmc.wixproj -c Release -p:ProductVersion=0.0.1 -p:BinariesDir=$PWD
```

The Windows service round trip (`internal/agent/svc`) installs the MSI, enrolls, upgrades to a
second MSI and uninstalls, so it is built only with the `servicetest` tag. The org's Test MSI
Install check builds the MSI as releases do and runs it on pull requests. To run it yourself, use
a disposable Windows machine without hvmc and an elevated prompt, with two MSI builds of
increasing version; it fails, rather than skips, when it is not elevated or hvmc is already there:

```powershell
$env:SERVICETEST_MSI = '<0.0.1>\hvmc.msi'; $env:SERVICETEST_MSI_UPGRADE = '<0.0.2>\hvmc.msi'
go test -tags servicetest -run '^TestServiceRoundTrip$' -count=1 -v ./internal/agent/svc/
```

The Debian package (`packaging/nfpm.yaml`) is built with
[nfpm](https://nfpm.goreleaser.com) (pinned in `tools/nfpm/go.mod`) from the binary in
`$BUILD_DIR`. The systemd round trip installs it, enrolls, upgrades it and purges it on a machine
with systemd as PID 1, as root; the org's Test Deb Install check builds the package as releases do
and runs it on pull requests. Run it only on a disposable machine without hvmc; its binary needs
the `servicetest` tag, which lets the test hang the agent or hold back its readiness:

```sh
export ARCH=amd64 BUILD_DIR="$PWD/bin/deb"
go build -tags servicetest -o "$BUILD_DIR/hvmc" ./cmd/hvmc
for VERSION in 0.0.1 0.0.2; do VERSION=$VERSION go tool -modfile=tools/nfpm/go.mod nfpm package -f packaging/nfpm.yaml -p deb -t "bin/hvmc_$VERSION.deb"; done
go test -c -tags servicetest -o bin/svc.test ./internal/agent/svc/
sudo SERVICETEST_DEB=bin/hvmc_0.0.1.deb SERVICETEST_DEB_UPGRADE=bin/hvmc_0.0.2.deb bin/svc.test -test.run '^TestServiceRoundTrip$' -test.v
```
