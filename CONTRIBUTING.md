# Running the tests

Run `make test` from the repository root with the Go toolchain specified in
[go.mod](go.mod). It runs `go test -v ./...`. Integration tests and runnable
examples start Cloud Spanner Emulator containers even when Omni is disabled.
No Cloud Spanner account or pre-existing emulator is required.

## Prepare a container runtime

Start Docker or a Testcontainers-compatible Podman API service. The test
process needs access to the daemon socket and the ports the daemon publishes.
The daemon needs registry access for images that are absent from its cache.
If the daemon runs in a VM, check port forwarding and the socket path when a
container starts but the readiness probe times out.

### Docker and Colima

Use the default Docker socket or set `DOCKER_HOST` to the reachable socket.
With the default Colima profile, point the test process at the host socket
and Ryuk at the socket inside the VM.

```sh
export DOCKER_HOST="unix://$HOME/.colima/default/docker.sock"
export TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock
make emulator-smoke
```

### Rootless Podman on Linux

With the Podman user socket active, run
the following in a shell dedicated to the tests.

```sh
export DOCKER_HOST="unix://$XDG_RUNTIME_DIR/podman/podman.sock"
export SPANEMUBOOST_TESTCONTAINERS_PROVIDER=podman
export TESTCONTAINERS_RYUK_DISABLED=true
make test
```

Ryuk removes abandoned test containers. Leave it enabled where supported.
The [rootless Podman CI job](.github/workflows/go.yml) disables it. With Ryuk
disabled, check for leftover containers if a test process is interrupted.
See [local runtime settings](docs/omni-runtime-environments.md) for socket
overrides with Colima or rootful Podman.

## Select coverage

| Command | Coverage |
| --- | --- |
| `make emulator-smoke` | A short container-backed Emulator check |
| `go test -race ./...` | Default suite with race detection |
| `SPANEMUBOOST_ENABLE_SPANBOLT_TESTS=1 go test -race ./...` | Also run experimental SpanBolt tests, as in CI |
| `make omni-smoke` | Selected experimental Spanner Omni tests, including Latest and Latest LTS |
| `SPANEMUBOOST_ENABLE_OMNI_TESTS=1 go test -p=1 -parallel=1 ./...` | Default suite plus opt-in Omni tests, run serially |

Unset `SPANNER_EMULATOR_HOST` before running the optional backends.
Allow roughly 4 GiB per active Omni container and time for multiple image
downloads. See the [Omni prerequisites](README.md#spanner-omni-experimental)
before enabling these tests.
