## Testing

Tests are configured to run inside a Docker container, ridding the need for tedious setup scripts. This allows for testing locally, during development, without affecting the environment.

The test directory looks like this:

```
test
├── regression          # daemon and CLI tests
│   ├── basic.bats
│   ├── cr.bats
│   ├── run.bats
│   ├── manage.bats
│   ├── ...
│   └── plugins         # one file per plugin, or combination of plugins
│       ├── containerd.bats
│       ├── gpu.bats
│       ├── gpu_runc.bats
│       ├── podman.bats
│       ├── runc.bats
│       ├── storage_s3.bats
│       ├── streamer.bats
│       └── ...
├── k8s                 # Kubernetes e2e tests
├── slurm               # SLURM e2e tests, on a Docker SLURM cluster
├── helpers             # shared helpers
└── workloads           # programs the tests run
```

Tests are grouped by functionality, and each plugin has its own test file. The tests of the install scripts are beside them, in `scripts` and `plugins/k8s/scripts`.

### Running tests

Running `make help` you'll see the following test commands:

```sh
Testing
  test                      Run all tests (PARALLELISM=<n>, GPU=[0|1], TAGS=<tags>, RETRIES=<retries>, DEBUG=[0|1])
  test-unit                 Run unit tests (with benchmarks), looking for data races
  test-scripts              Run the tests of the install scripts
  test-regression           Run regression tests (PARALLELISM=<n>, GPU=[0|1], TAGS=<tags>, RETRIES=<retries>, DEBUG=[0|1], REPORT=<name>, DAEMON_MODE=[both|isolated|persistent])
  test-k8s                  Run kubernetes e2e tests (PARALLELISM=<n>, GPU=[0|1], K3S_CONTAINERD=[external|embedded], K3S_VERSION=<v1.x.y+k3sN>, CONTAINERD_VERSION=<x.y.z>, TAGS=<tags>, RETRIES=<retries>, DEBUG=[0|1])
  test-slurm                Run slurm e2e tests (PARALLELISM=<n>, GPU=[0|1], TAGS=<tags>, RETRIES=<retries>, DEBUG=[0|1], SLURM_INSTALL=[builds|node-by-node|all-nodes|configless|none])
  test-enter                Enter the test environment
  test-enter-cuda           Enter the test environment (CUDA)
  test-k9s                  Enter k9s in the test environment
```

The script, regression, Kubernetes and SLURM tests run inside a Docker container using `cedana/cedana-test:latest`, or `cedana/cedana-test:cuda` if `GPU=1`; unit tests run on your machine. GPU tests are skipped by default, unless `GPU=1` is set.

The regression and Kubernetes suites enroll a cluster of their own with Cedana Cloud, and remove it when done. They need `CEDANA_CLOUD_URL`, `CEDANA_CLOUD_TOKEN_URL`, `CEDANA_CLOUD_CLIENT_ID` and `CEDANA_CLOUD_CLIENT_SECRET` in the environment (`test/helpers/cloud.bash` says what each is).

### Running GPU tests

Use `GPU=1` to include all GPU tests. If `GPU=0`, any tests that require GPU-support automatically get skipped. You may want to specify a low `PARALLELISM` value when running GPU tests, as each test requires a significant amount of RAM.

### Running specific tests

Use `TAGS` to filter tests by tags. For example, `make test-regression TAGS=runc` will run all tests tagged with `runc`. `make test-regression TAGS=runc,gpu` will run all tests tagged with `runc` and `gpu`. If `gpu` tag is included, you must set `GPU=1` to run the tests, otherwise they will be skipped.

### SLURM clusters

`make test-slurm` makes a SLURM cluster in Docker, puts Cedana on it and runs the same suites on it, whatever the cluster is like. An install is tested that way, by everything that follows it, and not by tests of its own. `SLURM_INSTALL` says how Cedana gets there:

| `SLURM_INSTALL` | The cluster |
| --- | --- |
| `builds` (default) | Your local builds, copied into the `/usr/local` that the nodes share |
| `node-by-node` | cedana-slurm's installer, on one node after another, each with a `/usr/local` of its own |
| `all-nodes` | The installer once, on the login node, for all nodes, which share `/usr/local` |
| `configless` | As `all-nodes`, on nodes that get SLURM's configuration from `slurmctld` |
| `none` | No Cedana: for the installer's own tests, `TAGS=slurm,installer` |

The installer takes published builds from Cedana Cloud. `SLURM_INSTALL_VERSIONS` names them, and `CEDANA_CLOUD_ENROLLMENT_TOKEN` is a token from the UI:

```sh
make test-slurm TAGS=slurm,preemption PREEMPT=1 SLURM_INSTALL=configless \
  SLURM_VERSION=25.05.9 SLURM_BASE_IMAGE=cedana/cedana-slurm-node:slurm-25-05-9-1 \
  SLURM_INSTALL_VERSIONS="VERSION=main CEDANA_VERSION=main" CEDANA_CLOUD_URL=https://cloud.cedana.ai
```

In CI, a SLURM version other than the newest is set up by the installer, each in another way, whenever the builds under test are published.

### Test modes

`make test-regression` runs the suite **two times** by default, in different modes:

1. Unique daemon & DB instance for each test.
2. Single persistent daemon & DB instance across a test suite.

This is to allow catching bugs that may arise due to the daemon's state being persisted across tests. Set `DAEMON_MODE=isolated` or `DAEMON_MODE=persistent` to run only one of them.

Each test command is also configured to run parallel-y, configured by the `PARALLELISM` variable passed to the test command. E.g. `make test-regression PARALLELISM=4` will run at most 4 tests in parallel at a time.

For mode 1, parallelism offers no benefits apart from fast execution time, as each test is completely isolated. However, for mode 2, parallelism may shed light on bugs in the daemon when it's handling multiple requests concurrently.
