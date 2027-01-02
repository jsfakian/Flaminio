# Flaminio developer and lab entry points. `make help` lists everything.
#
# Lab targets take VM=a|b|all (default all) and drive scripts/lab.sh, which runs commands on
# the test servers over SSH. Settings live in scripts/lab.conf and can be overridden from the
# environment.

SHELL := $(shell command -v bash)
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

CARGO     ?= $(shell command -v cargo 2>/dev/null || echo $(HOME)/.cargo/bin/cargo)
GO        ?= go
BUF       := $(GO) run github.com/bufbuild/buf/cmd/buf@v1.73.0
DATAPLANE := dataplane
LAB       := scripts/lab.sh
VM        ?= all
# Physical lab nodes (make phys-*): a, b or all.
PHYS      ?= all
CASES     ?= 50000
SEEDS     ?= 20000
RUNTIME   ?= 30
# Benchmarks measure reads by default: SSD/NVMe write results are not stable enough to rely on.
# JOBS=. runs everything, writes included.
JOBS      ?= read
JOURNAL   ?=
IMAGE     ?= .lab/disk.img
IMAGE_SIZE ?= 10G
# Seconds per cargo-fuzz target for `make fuzz` (follow-ups §6).
FUZZ_SECONDS ?= 60
SHELL_SCRIPTS := $(wildcard scripts/*.sh scripts/*/*.sh)
# Check tools, at pinned versions. The Go ones run through `go run`; the Rust ones are cargo
# subcommands: cargo install --locked cargo-deny@0.20.2 cargo-machete@0.9.2
STATICCHECK := $(GO) run honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOVULNCHECK := $(GO) run golang.org/x/vuln/cmd/govulncheck@v1.9.0
ACTIONLINT  := $(GO) run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
# A dated nightly, so Miri, the sanitizers and fuzzing do not change under CI
# (scripts/ci/toolchain.sh installs it); NIGHTLY=nightly for the latest.
NIGHTLY   ?= nightly-2026-10-28
COUNT     ?= 1
# go test's -timeout covers all COUNT runs of a package, and one meta/service run took 8 to 12
# minutes under -race on CI's machines (December 2026): COUNT=1 gives 21, under the job's 30. COUNT=20
# gives 50, under the nightly job's 60, so a real hang still prints its goroutine dump; 20 runs of
# meta/service no longer fit in it.
RACE_TIMEOUT ?= $(shell expr 20 + 3 \* $(COUNT) / 2)m
# The data plane crates with threads, io_uring or unsafe code, for the sanitizers.
SANITIZE_CRATES := -p flaminio-uring -p flaminio-store -p flaminio-node -p flaminio-net -p flaminio-io
# Instrumented builds go apart from the normal ones, under CARGO_TARGET_DIR when it is set (CI).
SANITIZE_TARGET := $(or $(CARGO_TARGET_DIR),target)
# QUICK=1 (pull requests): ThreadSanitizer skips the store's two long single-threaded tests, where
# it can find nothing; 3.5 of its 4 minutes. AddressSanitizer still runs them.
SANITIZE_TSAN_SKIP := $(if $(QUICK),-- --skip power_loss_anywhere --skip a_power_cut_with_commits_in_flight_keeps_a_prefix_of_them)

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} \
	    /^##@/ {printf "\n\033[1m%s\033[0m\n", substr($$0, 5)} \
	    /^[a-zA-Z0-9_-]+:.*## / {printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@printf '\nLab targets take VM=a|b|w|all|cluster (default all: a and b). Example: make vm-status VM=b\n'

##@ Development (local)

.PHONY: build release test test-fixture crash-test sim fuzz fuzz-regressions meta-interop clock-interop initialization-interop history-lies csi-mount-test csi-admission-test lint fmt proto meta-vectors geometry-vectors disk-demo clean
build: ## Build the data plane (debug) and the Go services
	cd $(DATAPLANE) && $(CARGO) build
	$(GO) build ./...

release: ## Build the data plane (release)
	cd $(DATAPLANE) && $(CARGO) build --release

test: ## Run all tests (Rust, with and without the lab's fixture, and Go, and the fuzz regression inputs)
	cd $(DATAPLANE) && $(CARGO) test
	$(MAKE) --no-print-directory test-fixture
	$(GO) test ./...
	$(MAKE) --no-print-directory fuzz-regressions

test-fixture: ## Tests of the three crates that have the lab's corruption fixture (#46), built with it
	cd $(DATAPLANE) && $(CARGO) test --locked --features flaminio-io/lab-tools -p flaminio-store -p flaminio-node -p flaminio-io

crash-test: ## Long crash-consistency campaign (CASES=50000)
	cd $(DATAPLANE) && PROPTEST_CASES=$(CASES) $(CARGO) test --release -p flaminio-store --test crash_consistency

sim: ## Replication-protocol simulation: SEEDS random runs, then every injected bug must be caught
	cd $(DATAPLANE) && $(CARGO) run --release -q -p flaminio-repl --example sim -- 0 $(SEEDS)
	cd $(DATAPLANE) && $(CARGO) test --release -q -p flaminio-repl -- --include-ignored

fuzz-regressions: ## Replay every committed fuzz regression input, on the stable toolchain (docs/issues/4)
	cd $(DATAPLANE)/fuzz && $(CARGO) test --lib --no-default-features

fuzz: ## Run every cargo-fuzz target for FUZZ_SECONDS each (installs nightly + cargo-fuzz if needed)
	FUZZ_SECONDS=$(FUZZ_SECONDS) NIGHTLY=$(NIGHTLY) scripts/dev/fuzz.sh

meta-interop: ## The data plane's Rust metadata client against the Go service, over mutual TLS
	CARGO=$(CARGO) scripts/dev/meta-interop.sh

clock-interop: ## Signed process handoffs: real Go mTLS issuer against Rust control/engine
	CARGO=$(CARGO) bash scripts/dev/clock-handoff-interop.sh

initialization-interop: ## Signed initialization tickets: real Go issuer against Rust verifier
	@initialization_vectors_file=$$(mktemp /tmp/flaminio-initialization.XXXXXX); \
	trap 'rm -f -- "$$initialization_vectors_file"' EXIT; \
	FLAMINIO_INITIALIZATION_VECTORS="$$initialization_vectors_file" $(GO) test ./pkg/captoken -run '^TestInitializationInteropVectors$$' -count=1; \
	cd $(DATAPLANE) && FLAMINIO_INITIALIZATION_VECTORS="$$initialization_vectors_file" $(CARGO) test -p flaminio-net --test initialization go_issued_initialization_credentials -- --exact --ignored

history-lies: ## The check of a chaos run's block histories names each lie of a lying device (#49)
	CARGO=$(CARGO) scripts/dev/history-lies.sh

csi-mount-test: ## Opt-in, local root (sudo): the CSI image's own tools on disposable ext4 loops, readonly raw block on a local flaminio-io's read-only ublk devices (#79); not in test/CI, never on lab VMs
	bash scripts/dev/csi-mount-test.sh

csi-admission-test: ## Opt-in, local Docker: the CSI admission policy on a real kube-apiserver v1.35.0 (#79); not in test/CI, never the lab
	bash scripts/dev/csi-admission-test.sh

lint: ## clippy (warnings are errors), rustfmt, go vet, gofmt, buf lint, shellcheck, actionlint
	cd $(DATAPLANE) && $(CARGO) clippy --all-targets -- -D warnings && $(CARGO) fmt --check
	cd $(DATAPLANE) && $(CARGO) clippy --all-targets --features flaminio-io/lab-tools -p flaminio-store -p flaminio-node -p flaminio-io -- -D warnings
	cd $(DATAPLANE)/fuzz && $(CARGO) clippy --all-targets --all-features -- -D warnings && $(CARGO) fmt --check
	$(GO) vet ./...
	@test -z "$$(gofmt -l api meta pkg control)" || { echo "gofmt needed:"; gofmt -l api meta pkg control; exit 1; }
	$(BUF) lint
	@if command -v shellcheck >/dev/null; then shellcheck -x $(SHELL_SCRIPTS) && echo "shellcheck: ok"; \
	 else echo "shellcheck not installed (brew install shellcheck); skipped"; fi
	@bash scripts/tools/fixture-feature-lint.sh .
	@bash scripts/tools/fixture-feature-lint-test.sh
	@bash scripts/tools/deploy-test.sh
	@bash scripts/tools/bench-reference-test.sh
	@bash scripts/tools/bench-ab-harness-test.sh
	@bash scripts/tools/multi-volume-test.sh
	@python3 scripts/tools/measurement-reports-test.py
	@bash scripts/tools/node-scripts-test.sh
	@bash scripts/tools/meta-flags-test.sh
	@bash scripts/tools/clock-handoff-test.sh
	@bash scripts/tools/lab-deletion-test.sh
	@bash scripts/tools/block-contracts-test.sh
	@bash scripts/tools/drain-unattached-test.sh
	@bash scripts/tools/dirty-resync-test.sh
	@bash scripts/tools/releases-test.sh
	@bash scripts/tools/capacity-test.sh
	@bash scripts/tools/rebuild-test.sh
	@bash scripts/tools/scrub-test.sh
	@bash scripts/tools/gray-failure-test.sh
	@bash scripts/tools/chaos-guest-test.sh
	@bash scripts/tools/chaos-heal-test.sh
	@bash scripts/tools/chaos-history-test.sh
	@bash scripts/tools/csi-expand-test.sh
	@bash scripts/tools/qos-check-test.sh
	@bash scripts/tools/pki-renew-test.sh
	@bash scripts/tools/rotation-test.sh
	@bash scripts/tools/lab-kubernetes-test.sh
	@bash scripts/tools/phys-node-test.sh
	@bash scripts/tools/failover-policy-test.sh
	@bash scripts/tools/csi-install-check-test.sh
	@bash scripts/tools/csi-mount-test-guards-test.sh
	@bash scripts/tools/csi-admission-test-guards-test.sh
	@bash scripts/tools/identity-activation-test.sh
	$(ACTIONLINT)

fmt: ## Format Rust and Go code
	cd $(DATAPLANE) && $(CARGO) fmt
	gofmt -w meta pkg control

proto: ## Regenerate Go code from api/proto (buf and plugins run at pinned versions)
	$(BUF) lint
	$(BUF) generate

meta-vectors: ## Regenerate metadata transition and initialization vectors from the Rust model
	cd $(DATAPLANE) && $(CARGO) run -q -p flaminio-repl --example meta_vectors > ../meta/testdata/isr-vectors.jsonl
	cd $(DATAPLANE) && $(CARGO) run -q -p flaminio-repl --example identity_vectors > ../meta/testdata/isr-identity-vectors.jsonl
	cd $(DATAPLANE) && $(CARGO) run -q -p flaminio-repl --example initialization_vectors > ../meta/testdata/initialization-v1.json

geometry-vectors: ## Check shared volume-geometry admission vectors in Go and Rust
	$(GO) test ./pkg/geometry -count=1
	cd $(DATAPLANE) && $(CARGO) test -p flaminio-repl geometry::tests::shared_vectors -- --exact

##@ Checks (CI runs these too: docs/ci.md)

.PHONY: hygiene race contracts miri sanitize
hygiene: ## Advisories/licenses, vendored source integrity, unused crates, rustdoc and Go checks
	python3 $(DATAPLANE)/vendor/check-libublk.py
	cd $(DATAPLANE) && $(CARGO) deny check
	cd $(DATAPLANE)/fuzz && $(CARGO) deny check
	cd $(DATAPLANE) && $(CARGO) machete
	cd $(DATAPLANE) && RUSTDOCFLAGS="-D warnings" $(CARGO) doc --no-deps --workspace --quiet
	$(STATICCHECK) ./...
	$(GOVULNCHECK) ./...
	$(GO) mod verify
	$(GO) mod tidy -diff

race: ## Go tests under the race detector, in random order, with goroutine-leak checks (COUNT=1)
	$(GO) test -race -shuffle=on -count=$(COUNT) -timeout=$(RACE_TIMEOUT) ./...

contracts: ## Generated code, shared vectors, fuzz lockfile and Rust/Go interop
	$(MAKE) --no-print-directory proto meta-vectors geometry-vectors
	git diff --exit-code -- api/gen meta/testdata
	cd $(DATAPLANE)/fuzz && $(CARGO) metadata --locked --format-version 1 >/dev/null
	$(GO) test ./meta/service -count=1 -run '^TestReplicaIdentityV4Fixture$$'
	$(MAKE) --no-print-directory meta-interop clock-interop initialization-interop history-lies

miri: ## Miri (nightly) on the data plane's unsafe code that runs without system calls
	cd $(DATAPLANE) && MIRIFLAGS=-Zmiri-strict-provenance $(CARGO) +$(NIGHTLY) miri test -p flaminio-uring --lib aligned::tests::

sanitize: ## AddressSanitizer with leak detection, then ThreadSanitizer, on the data plane's tests (Linux, nightly; QUICK=1 for pull requests)
	cd $(DATAPLANE) && CARGO_TARGET_DIR=$(SANITIZE_TARGET)/asan RUSTFLAGS=-Zsanitizer=address \
	    $(CARGO) +$(NIGHTLY) test --target x86_64-unknown-linux-gnu $(SANITIZE_CRATES) --lib --tests
	cd $(DATAPLANE) && CARGO_TARGET_DIR=$(SANITIZE_TARGET)/tsan RUSTFLAGS=-Zsanitizer=thread \
	    $(CARGO) +$(NIGHTLY) test -Zbuild-std --target x86_64-unknown-linux-gnu $(SANITIZE_CRATES) --lib --tests $(SANITIZE_TSAN_SKIP)

disk-demo: release ## Format and inspect a sparse disk image (IMAGE, IMAGE_SIZE)
	@mkdir -p $(dir $(IMAGE))
	$(DATAPLANE)/target/release/flaminio-disk format $(IMAGE) --size $(IMAGE_SIZE) --label demo --force
	$(DATAPLANE)/target/release/flaminio-disk inspect $(IMAGE)

clean: ## Remove build output
	cd $(DATAPLANE) && $(CARGO) clean

##@ Lab: servers

.PHONY: lab-check host-prep lab-up
lab-check: ## Check SSH, sudo, KVM and libvirt on the servers
	$(LAB) check $(VM)

host-prep: ## Install KVM/libvirt, storage pool, network and ufw rules (idempotent)
	$(LAB) host-prep $(VM)

lab-up: host-prep vm-create net-setup provision deploy net-check ## Everything from scratch: hosts, VMs, network, toolchain, build

##@ Lab: VMs

.PHONY: vm-create vm-start vm-stop vm-restart vm-redefine vm-console-log vm-status vm-destroy vm-ssh vm-console provision
vm-create: ## Create and boot VMs (idempotent)
	$(LAB) create $(VM)

vm-start: ## Start VMs
	$(LAB) start $(VM)

vm-stop: ## Shut VMs down
	$(LAB) stop $(VM)

vm-restart: ## Reboot VMs (FORCE=1 for a hard reset of a hung guest)
	FORCE=$(FORCE) $(LAB) restart $(VM)

vm-redefine: ## Apply the current libvirt template to existing VMs (next boot)
	$(LAB) redefine $(VM)

vm-console-log: ## End of a VM's console log (VM=a or VM=b)
	$(LAB) console-log $(if $(filter all,$(VM)),a,$(VM))

vm-status: ## State, kernel, ublk, data disk and toolchain of each VM
	$(LAB) status $(VM)

vm-destroy: ## Delete VMs and their disks (needs CONFIRM=yes)
	CONFIRM=$(CONFIRM) $(LAB) destroy $(VM)

vm-ssh: ## Interactive shell in a VM (VM=a or VM=b)
	$(LAB) ssh $(if $(filter all,$(VM)),a,$(VM))

vm-console: ## Serial console of a VM (VM=a or VM=b; exit with Ctrl-])
	$(LAB) console $(if $(filter all,$(VM)),a,$(VM))

provision: ## Install the toolchain and load ublk in the VMs
	$(LAB) provision $(VM)

##@ Lab: ublk frontend (MVP step 4)

.PHONY: ublk-up ublk-down ublk-status ublk-smoke bench-ublk
UVM = $(if $(filter all,$(VM)),a,$(VM))
ublk-up: ## Start flaminio-io serving /dev/ublkb0 in a VM (default a; FORMAT=1 reformats the disk)
	FORMAT=$(FORMAT) $(LAB) ublk up $(UVM)

ublk-down: ## Stop flaminio-io and remove the ublk device
	$(LAB) ublk down $(UVM)

ublk-status: ## flaminio-io service state, device geometry, recent log
	$(LAB) ublk status $(UVM)

ublk-smoke: ## ext4 + files + daemon restart + checksum verification on /dev/ublkb0
	$(LAB) ublk smoke $(UVM)

bench-ublk: ## fio reads on /dev/ublkb0 (RUNTIME); fills 32 GiB first, every run
	RUNTIME=$(RUNTIME) $(LAB) ublk fio $(UVM)

##@ Lab: replication (MVP step 5)

.PHONY: repl-up repl-down repl-verify repl-fault
repl-up: ## RF=2: replica service on fl-b, fl-a's /dev/ublkb0 mirroring to it (FORMAT=1 reformats both)
	FORMAT=$(FORMAT) $(LAB) repl-up

repl-down: ## Stop the target on fl-a and the replica on fl-b
	$(LAB) repl-down

repl-verify: ## Stop both sides and check that the two replicas hold identical data
	$(LAB) repl-verify

repl-fault: ## Verified writes while the replica is stopped and restarted; then repl-verify
	$(LAB) repl-fault

##@ Lab: network

.PHONY: net-setup net-teardown net-check
net-setup: ## Port forwards on both hosts: replication to fl-b, overlay (UDP) to every VM
	$(LAB) net-setup

net-teardown: ## Remove the port forwards
	$(LAB) net-teardown

net-check: ## End-to-end check: fl-a -> rhythm-backup -> fl-b
	$(LAB) net-check

##@ Lab: metadata (phase 1; VM=w is the witness, VM=cluster all three)

.PHONY: node-up node-down node-status vol-create vol-attach vol-show vol-delete node-fault node-fault-both multi-vol
node-up: ## Phase-1 nodes (MAX_VOLUMES=8, MAX_MAINTENANCE=2, SCRUB_RATE_MIB=32, SCRUB_PERIOD_HOURS=336 or off, STATE_DIR=/var/lib/flaminio; FORMAT=1 reformats disks and writes a new store UUID)
	FORMAT=$(or $(FORMAT),0) $(LAB) node up $(VM)

node-down: ## Stop the phase-1 nodes
	$(LAB) node down $(VM)

node-status: ## Phase-1 node state
	$(LAB) node status $(VM)

vol-create: ## Create the test volume (VOL, VOL_SIZE, VOL_CHUNK in lab.conf; needs identity mode ACTIVE)
	$(LAB) vol create

vol-attach: ## Attach the test volume and report its allocated device path (VM=a|b)
	$(LAB) vol attach $(if $(filter-out all,$(VM)),$(VM),a)

vol-show: ## The test volume: epoch, target, ISR per chunk (after activation, GetVolume reports replica_refs)
	$(LAB) vol show

vol-delete: ## Delete the test volume, and its replicas on its nodes; waits for its tombstone to go
	$(LAB) vol delete

node-fault: ## Verified VOL writes through fl-b restart and failover; optional OTHER load ends before fl-a stops
	$(LAB) node-fault

node-fault-both: ## Run node-fault for VOL and VOL2 with roles swapped
	$(LAB) node-fault-both

multi-vol: ## Two distinct verified volumes for at least 10 minutes, then depose one (VOL2=vol2)
	$(LAB) multi-vol

.PHONY: block-contracts
block-contracts: ## The kernel's view of the block durability contract (#84), on a 1 GiB volume of its own (NODE=a|b|physical node, CONFIRM=yes); then VOL=<run> make vol-delete
	NODE='$(or $(NODE),a)' CONFIRM='$(CONFIRM)' scripts/checks/block-contracts.sh

.PHONY: data-node-up agent-disks drain-test domain-drain-test drain-unattached
data-node-up: ## fl-c, a third data node: VM, overlay, identities, build, disk claimed by the node agent, node
	$(LAB) data-node-up

agent-disks: ## Every block device of a VM with the claim policy's verdict (VM=c by default)
	$(LAB) agent disks $(if $(filter-out all,$(VM)),$(VM),c)

drain-test: ## Verified writes while fl-b is drained into fl-c; fl-c alone then serves every byte; replicas moved back
	$(LAB) drain-test

domain-drain-test: ## Drains keep a zone/strict volume's zones, or fail and say why; bestEffort falls back (no other volume may exist)
	$(LAB) domain-drain-test

drain-unattached: ## Drains of fl-b move volumes that no client holds, through a crash of the maintenance node; ends with drain-test (SIZE=4G; no other volume may exist)
	SIZE='$(or $(SIZE),4G)' scripts/checks/drain-unattached.sh

.PHONY: capacity-check
capacity-check: ## Creates and a move charge the nodes' capacity ledgers and stop at the watermark; deletions give it back (volumes of its own, no data)
	scripts/checks/capacity.sh

.PHONY: rebuild-test
rebuild-test: ## Automatic rebuild: fl-b stopped, then declared failed, under verified writes; each node alone then serves every byte (no other volume may exist)
	$(LAB) rebuild-test

.PHONY: scrub-start scrub-stop scrub-status scrub-build scrub-check
scrub-start: ## Start a scrub pass: a node reads and checks every stored block of its own disk (VM=a|b|c or a physical node; default a and b)
	$(LAB) scrub-start $(VM)

scrub-stop: ## Stop the scrub pass that runs (VM as above)
	$(LAB) scrub-stop $(VM)

scrub-status: ## The scrub's running and last pass, with their findings, as JSON (VM as above)
	$(LAB) scrub-status $(VM)

scrub-build: ## Before a measurement: every data node, or VM="a rhythm", runs its installed build, without the lab's corruption fixture
	$(LAB) scrub-build $(filter-out all,$(VM))

scrub-check: ## A block damaged on a replica's disk is found by a scrub, and put back (TARGET=a|b|c CONFIRM=yes; needs LAB_TOOLS=1 make deploy); RESTORE=<run> after a killed run; then VOL=<run> make vol-delete
	TARGET='$(TARGET)' RESTORE='$(RESTORE)' CONFIRM='$(CONFIRM)' $(LAB) scrub-check

.PHONY: gray-failure-check
gray-failure-check: ## With the link of a replica's node slow, reads go to the other replica and come back once (TARGET=c REPLICAS="a b" MODE=before|after CONFIRM=yes; nothing may be attached); takes the lab over, needs make data-node-up
	TARGET='$(TARGET)' REPLICAS='$(REPLICAS)' MODE='$(MODE)' CONFIRM='$(CONFIRM)' scripts/checks/gray-failure.sh

.PHONY: chaos
chaos: ## ROUNDS (4) of random faults on VOL (vol1) under SIZE (4G) of verified writes, each ending with the target killed and a verified failover; then four blocks' histories are checked for lost writes and stale reads (SEED=n: the same faults again)
	@$(LAB) chaos

.PHONY: chaos-heal
chaos-heal: ## Undoes what an interrupted chaos run left: its faults, clients and fio jobs (RUN_DIR=.lab/chaos/run-<16 hex>); safe to repeat
	@scripts/checks/chaos-heal.sh

.PHONY: bench-writes
bench-writes: ## Writes against raw O_DSYNC, each run from an empty, reset disk (NODE=b, RF=1, REPS=3, IDLE=300, SETTLE=300, ROUND=60, JOBS=regex, RETRIES=n, RESUME=dir); hours
	NODE=$(or $(NODE),b) RF=$(or $(RF),1) REPS=$(or $(REPS),3) IDLE=$(or $(IDLE),300) ROUND=$(or $(ROUND),60) \
	    JOBS='$(if $(filter file,$(origin JOBS)),.,$(JOBS))' $(LAB) bench-writes

.PHONY: bench-reads
bench-reads: ## VOL (vol1) against the raw disk where its data is (MODE=zero-copy|verify, NODE=b, REPS=3, RUNTIME=30, QUEUES=1, POLL_US=0, NUMJOBS=1, DEFER_TASKRUN=0, JOBS=regex)
	MODE=$(or $(MODE),zero-copy) NODE=$(or $(NODE),b) REPS=$(or $(REPS),3) RUNTIME=$(RUNTIME) FILL=$(FILL) \
	    QUEUES=$(or $(QUEUES),1) POLL_US=$(or $(POLL_US),0) NUMJOBS=$(or $(NUMJOBS),1) \
	    DEFER_TASKRUN=$(or $(DEFER_TASKRUN),0) JOBS='$(if $(filter file,$(origin JOBS)),.,$(JOBS))' $(LAB) bench-reads

.PHONY: bench-pod
bench-pod: ## Reads from a pod with a 16 GiB Flaminio volume (NODE=fl-b, RUNTIME=30), against the node's raw disk
	NODE=$(or $(NODE),fl-b) RUNTIME=$(RUNTIME) KEEP=$(KEEP) $(LAB) bench-pod

.PHONY: bench-ab
bench-ab: ## Physical-host A/B campaign (A=rev B=rev): reads, then reset-disk writes; hours
	$(LAB) bench-ab

.PHONY: partition-test
partition-test: ## fl-a (the target) cut off the overlay, fl-b takes over: no stale reads, no lost writes (HOLD=30 s)
	HOLD=$(or $(HOLD),30) $(LAB) partition

.PHONY: pki-issue pki-renew rotation-test mesh-up mesh-down mesh-check etcd-up etcd-down etcd-status meta-up meta-flags meta-down meta-status meta-smoke cluster-up
cluster-up: ## fl-w, overlay, identities, etcd and the metadata service on a, b and w
	$(LAB) create w
	$(LAB) provision w
	$(LAB) net-setup
	$(LAB) mesh up
	$(LAB) pki issue
	$(LAB) etcd up
	$(LAB) meta up

pki-issue: ## (Re)issue the certificates of fl-a, fl-b and fl-w (VM=c: of fl-c) but the CSI controller's (make csi-deploy, pki-renew), with new keys made in the VMs (CAs in .lab/pki; CERT_LIFE=24h instead of 30 days); no restart needed
	CERT_LIFE='$(CERT_LIFE)' $(LAB) pki issue $(if $(filter-out all,$(VM)),$(VM),cluster)

pki-renew: ## Renew the certificates with less than half their life left, on every VM (VM="a rhythm": on these; EVERY=1h: again and again; CERT_LIFE=24h; FORCE=1: all); restarts nothing
	CERT_LIFE='$(CERT_LIFE)' EVERY='$(EVERY)' FORCE='$(FORCE)' $(LAB) pki renew $(filter-out all,$(VM))

rotation-test: ## Many certificate rotations under load, with no restart (HOURS=6 CERT_LIFE=30m EVERY=2m; the week: HOURS=168 CERT_LIFE=24h EVERY=1h; EXPIRE=c: then let fl-c's expire); issues 30-day ones when it ends
	HOURS='$(or $(HOURS),6)' CERT_LIFE='$(or $(CERT_LIFE),30m)' EVERY='$(or $(EVERY),2m)' EXPIRE='$(EXPIRE)' scripts/checks/rotation.sh

mesh-up: ## WireGuard overlay between fl-a, fl-b and fl-w (10.77.0.0/24)
	$(LAB) mesh up

mesh-down: ## Stop the overlay
	$(LAB) mesh down

mesh-check: ## Ping every VM pair over the overlay
	$(LAB) mesh check

etcd-up: ## etcd member on each VM (default all three)
	$(LAB) etcd up $(if $(filter-out all,$(VM)),$(VM),cluster)

etcd-down: ## Stop etcd members
	$(LAB) etcd down $(if $(filter-out all,$(VM)),$(VM),cluster)

etcd-status: ## etcd member status
	$(LAB) etcd status $(if $(filter-out all,$(VM)),$(VM),cluster)

meta-up: ## Build flaminio-meta for Linux and run it on each VM (identity mode starts LEGACY until enroll-store activate; keeps the flags of meta-flags)
	$(LAB) meta up $(if $(filter-out all,$(VM)),$(VM),cluster)

meta-flags: ## Restart the metadata service with a flag on or off, one instance at a time (VOLUME_EXPANSION=0|1, QOS=0|1, one that is not given stays; META_WAIT=60 s for each; turn one on only once every metadata instance and data plane runs this version, which nothing checks; lab only: after a rollback, grown and limited volumes cannot be served)
	VOLUME_EXPANSION='$(VOLUME_EXPANSION)' QOS='$(QOS)' $(LAB) meta flags $(if $(filter-out all,$(VM)),$(VM),cluster)

meta-down: ## Stop the metadata service
	$(LAB) meta down $(if $(filter-out all,$(VM)),$(VM),cluster)

meta-status: ## Metadata service state
	$(LAB) meta status $(if $(filter-out all,$(VM)),$(VM),cluster)

meta-smoke: ## End-to-end metadata check, including the loss of one and two etcd members (needs identity mode ACTIVE)
	$(LAB) meta-smoke

##@ Lab: Kubernetes (upstream v1.35.0 through kubeadm: control plane on fl-w, workers fl-a and fl-b, over the overlay)

.PHONY: k8s-up k8s-down k8s-status k8s-smoke k8s-uninstall k8s-inventory kubeconfig k8s-tunnel kubectl
k8s-up: ## Install containerd and kubeadm/kubelet/kubectl v1.35.0 (pins in lab.conf), init, flannel, join; kubelet inventories; writes .lab/kubeconfig
	$(LAB) k8s up

k8s-down: ## Stop the kubelet, its pods and containerd on every VM (keeps the cluster's state)
	$(LAB) k8s down

k8s-status: ## containerd and kubelet on each VM, nodes and pods
	$(LAB) k8s status

k8s-inventory: ## Tighten fl-a's and fl-b's kubelet root (root:root, go-w), verify their kubelet (exactly upstream v1.35.0) and write /etc/flaminio/kubelet-inventory.json
	$(LAB) k8s inventory

k8s-smoke: ## Pods on fl-a and fl-b through a service over the overlay; Pod Security enforced; the witness takes no pods
	$(LAB) k8s smoke

k8s-uninstall: ## kubeadm reset and remove Kubernetes (and any k3s) and their state from every VM (CONFIRM=yes)
	CONFIRM=$(CONFIRM) $(LAB) k8s uninstall

kubeconfig: ## (Re)write .lab/kubeconfig for kubectl on this workstation, through k8s-tunnel
	$(LAB) k8s kubeconfig

k8s-tunnel: ## Forward 127.0.0.1:16443 to the API server (foreground; KUBECONFIG=.lab/kubeconfig)
	$(LAB) k8s tunnel

kubectl: ## kubectl on fl-w, no tunnel needed: make kubectl ARGS='get pods -A'
	$(LAB) kubectl $(ARGS)

.PHONY: csi-deploy csi-status csi-logs csi-test csi-expand qos-check csi-failover csi-undeploy
csi-deploy: ## Inventories, image, rbac.yaml, install check, admission.yaml, driver.yaml, live install check (needs node-up)
	$(LAB) csi deploy

csi-status: ## CSI pods, StorageClass, PVs, VolumeAttachments, the test pod
	$(LAB) csi status

csi-logs: ## Recent logs of the CSI controller and node plugins
	$(LAB) csi logs

csi-test: ## A pod writes to a Flaminio PVC, moves to the other node, verifies its data; then readonly raw block on its first node (KEEP=1 keeps them; CSI_TEST_NODES="rhythm rhythm-backup": on those two Nodes)
	KEEP=$(KEEP) CSI_TEST_NODES="$(CSI_TEST_NODES)" $(LAB) csi test

csi-expand: ## A block and an ext4 claim grow from 4 to 6 GiB while no pod uses them, then move to the other node with their data (CSI_TEST_NODES="rhythm rhythm-backup"; needs make meta-flags VOLUME_EXPANSION=1)
	CSI_TEST_NODES='$(CSI_TEST_NODES)' scripts/checks/csi-expand.sh

qos-check: ## fio on a raw block claim with limits, on the first node: no faster than they allow, not much slower, no kernel timeout (CSI_TEST_NODES="rhythm rhythm-backup"; needs make meta-flags QOS=1)
	CSI_TEST_NODES='$(CSI_TEST_NODES)' scripts/checks/qos-check.sh

csi-failover: ## Refused on lab VMs (issue #82): no supported shutdown authority; physical-host qualification is separate
	KEEP=$(KEEP) $(LAB) csi failover

csi-undeploy: ## Remove the test namespace, the CSI driver and its admission policy
	$(LAB) csi undeploy

##@ Lab: physical nodes (rhythm and rhythm-backup as qualified data nodes and Kubernetes workers; docs/lab.md; PHYS=a|b|all)

.PHONY: phys-up phys-down phys-status phys-firewall
phys-up: ## Data device, separate containerd, Kubernetes join, overlay, identities, flaminio-io and its node on the servers (CLOCK_ATTESTATION=user-2026-12-11 writes the clock contract)
	CLOCK_ATTESTATION=$(CLOCK_ATTESTATION) $(LAB) phys up $(PHYS)

phys-down: ## Remove all of it from the servers; keeps rhythm-backup's md array and volume group (CONFIRM=yes)
	CONFIRM=$(CONFIRM) $(LAB) phys down $(PHYS)

phys-status: ## The servers' containerd, kubelet, data plane, overlay and data device
	$(LAB) phys status $(PHYS)

phys-firewall: ## ufw on the servers: in on wg0, and the overlay port from the other server only
	$(LAB) phys firewall $(PHYS)

##@ Demo (Mac control plane + fl-a/fl-b workers; see docs/demo.md)

.PHONY: demo-up demo-down demo demo-obs demo-longhorn demo-compare
demo-up: ## Lima k3s CP on this Mac + join fl-a/fl-b (requires DEMO_CP_SRC_IP=…; k8s-uninstall first; the CSI node plugin refuses k3s)
	DEMO_CP_SRC_IP=$(DEMO_CP_SRC_IP) DEMO_CP_ENDPOINT=$(DEMO_CP_ENDPOINT) scripts/demo/demo-up.sh

demo-down: ## Tear down demo namespaces; RESTORE_LAB_K8S=1 then runs k8s-uninstall and k8s-up (the kubeadm lab); DESTROY_LIMA=1 deletes Lima
	RESTORE_LAB_K8S=$(RESTORE_LAB_K8S) DESTROY_LIMA=$(DESTROY_LIMA) KEEP_MONITORING=$(KEEP_MONITORING) scripts/demo/reset.sh

demo-obs: ## Prometheus + Grafana + status exporter + scoreboard (needs demo-up + helm)
	scripts/demo/observability.sh

demo-longhorn: ## Optional Longhorn install for live comparison (LONGHORN_VERSION in lab.conf)
	scripts/demo/install-longhorn.sh

demo-compare: ## Wall-clock provision compare Flaminio vs Longhorn (if installed)
	scripts/demo/bench-compare.sh

demo: ## Interactive talk track (SCENARIOS=0,1,2,… DEMO_AUTO=1 unattended; LONGHORN=1 for live compare)
	SCENARIOS='$(SCENARIOS)' DEMO_AUTO=$(DEMO_AUTO) LONGHORN=$(LONGHORN) scripts/demo/demo.sh

##@ Test suites

.PHONY: check lab-test
check: lint test sim meta-interop clock-interop ## Everything that runs on this workstation: lint, tests, simulation, Rust/Go interop

lab-test: ## Every lab test, in order: overlay, metadata, node fault, partition, Kubernetes, CSI (about 30 min)
	$(LAB) mesh check
	$(LAB) meta-smoke
	$(LAB) node-fault
	HOLD=$(or $(HOLD),30) $(LAB) partition
	$(LAB) k8s smoke
	$(LAB) csi test

##@ Lab: build, test, benchmark

.PHONY: deploy vm-lint vm-test vm-crash-test bench-raw bench-store
# As a part of lab-up it takes no LAB_TOOLS: a fixture build is only ever asked for by name.
deploy: ## Copy the working tree to the VMs and build (release; LAB_TOOLS=1: flaminio-io with the lab's corruption fixture, until the next deploy)
	LAB_TOOLS='$(if $(filter deploy,$(MAKECMDGOALS)),$(LAB_TOOLS))' $(LAB) deploy $(VM)

vm-lint: ## clippy inside a VM: also checks the Linux-only code (io_uring, ublk)
	$(LAB) lint $(if $(filter all,$(VM)),a,$(VM))

vm-test: ## Run the test suite inside a VM on Linux (default VM a)
	$(LAB) test $(if $(filter all,$(VM)),a,$(VM))

vm-crash-test: ## Long crash-test campaign inside a VM (CASES)
	PROPTEST_CASES=$(CASES) $(LAB) test $(if $(filter all,$(VM)),a,$(VM)) -p flaminio-store --test crash_consistency

bench-raw: ## fio baseline on the raw data disks (RUNTIME, JOBS=regex; default reads, JOBS=. adds writes, which destroy data)
	RUNTIME=$(RUNTIME) JOBS='$(JOBS)' $(LAB) bench-raw $(VM)

bench-store: ## Replica-store benchmark (RUNTIME, JOBS=regex, default reads; FORMAT=0 reuses the disk, else reformats)
	RUNTIME=$(RUNTIME) JOBS='$(JOBS)' JOURNAL='$(JOURNAL)' $(LAB) bench-store $(VM)
