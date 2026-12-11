package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flaminio/flaminio/control/failover"
	"github.com/flaminio/flaminio/pkg/pki"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestFailoverDefaultAuthority covers S2/S5/S9 startup defaults: observe-only when unset,
// unsupported profiles rejected, scoped recovery unavailable.
func TestFailoverDefaultAuthority(t *testing.T) {
	if failover.ScopedRecoveryAvailable() {
		t.Fatal("scoped partition recovery must stay unavailable")
	}

	// Empty --failover-authority-config is observe-only: Controller with nil Authority
	// never marks (see control/failover tests). Here we assert config parsing rejects
	// anything other than manual-lockout-v1 before the process would start mutating.
	pub := make([]byte, 32)
	pub[0] = 1
	cfg := map[string]any{
		"version":     1,
		"profile":     "cloud-power-sample-v1",
		"cluster_uid": "cluster-1",
		"proof_dir":   "/var/lib/flaminio/proofs",
		"keys": []map[string]string{{
			"key_id":     "ops1",
			"public_key": base64.StdEncoding.EncodeToString(pub),
		}},
		"inventory": []map[string]string{{
			"node_name":  "fl-a",
			"node_uid":   "uid-a",
			"machine_id": "machine-a",
		}},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = failover.ParseManualLockoutConfig(raw)
	if err == nil || !strings.Contains(err.Error(), "unsupported failover authority profile") {
		t.Fatalf("unsupported profile must be fatal: %v", err)
	}

	cfg["profile"] = failover.ManualLockoutProfile
	raw, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := failover.ParseManualLockoutConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Profile != failover.ManualLockoutProfile {
		t.Fatalf("%+v", parsed)
	}

	// run() without a mode fails closed.
	if err := run(nil); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("got %v", err)
	}
	if err := run([]string{"failover"}); err == nil || !strings.Contains(err.Error(), "--meta") {
		t.Fatalf("failover without PKI/meta must fail before authority work: %v", err)
	}
}

// agentFiles writes a node agent's client certificate, key and CA into dir, so that
// DialMeta succeeds (it does not connect) and run reaches the node plugin's own checks.
func agentFiles(t *testing.T, dir string) pki.Files {
	t.Helper()
	ca, err := pki.NewCA("test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	key, csr, err := pki.NewKeyAndCSR()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Sign(csr, pki.Request{ID: pki.NodeID("flaminio.test", "fl-a", "agent"), Validity: time.Hour, Usage: pki.Client})
	if err != nil {
		t.Fatal(err)
	}
	f := pki.Files{Cert: filepath.Join(dir, "agent.crt"), Key: filepath.Join(dir, "agent.key"), CA: filepath.Join(dir, "ca.crt")}
	for path, b := range map[string][]byte{f.Cert: cert, f.Key: key, f.CA: ca.CertPEM()} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// 79-U7b-1/3 (independent U7b tests): node mode refuses, before any listener and with no
// fallback, without --node-id, --kubelet-profile or --kubelet-inventory (none has a
// default) and without the in-cluster Kubernetes API; the endpoint's socket is never
// created. Controller and failover modes need none of the node flags.
func TestNodeModeRefusesBeforeListening(t *testing.T) {
	dir := t.TempDir()
	f := agentFiles(t, dir)
	sock := filepath.Join(dir, "csi.sock")
	base := []string{"node", "--endpoint=unix://" + sock, "--meta=127.0.0.1:1", "--cert=" + f.Cert, "--key=" + f.Key, "--ca=" + f.CA,
		"--control-socket=" + filepath.Join(dir, "node.sock")}
	node := []string{"--node-id=fl-a", "--kubelet-profile=kubernetes-v1.35.0", "--kubelet-inventory=" + filepath.Join(dir, "inventory.json")}
	without := func(drop string) []string {
		var out []string
		for _, a := range node {
			if !strings.HasPrefix(a, drop+"=") {
				out = append(out, a)
			}
		}
		return append(append([]string{}, base...), out...)
	}
	// Not in a Pod: the in-cluster API is unavailable.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	for _, x := range []struct {
		name string
		args []string
		want string
	}{
		{"no --node-id", without("--node-id"), "--node-id, --kubelet-profile and --kubelet-inventory are required"},
		{"no --kubelet-profile", without("--kubelet-profile"), "--node-id, --kubelet-profile and --kubelet-inventory are required"},
		{"empty --kubelet-profile", append(without("--kubelet-profile"), "--kubelet-profile="), "--node-id, --kubelet-profile and --kubelet-inventory are required"},
		{"no --kubelet-inventory", without("--kubelet-inventory"), "--node-id, --kubelet-profile and --kubelet-inventory are required"},
		{"no in-cluster API", without(""), "node plugin needs the in-cluster Kubernetes API"},
		{"another profile, no in-cluster API", append(without("--kubelet-profile"), "--kubelet-profile=kubernetes-v1.34.0"), "node plugin needs the in-cluster Kubernetes API"},
	} {
		err := run(x.args)
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Fatalf("%s: %v", x.name, err)
		}
		if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: the refused node plugin created its endpoint: %v", x.name, err)
		}
	}
	// The in-cluster API needs both the service address and the Pod's service account.
	t.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "1")
	if _, statErr := os.Stat("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"); statErr == nil {
		t.Skip("this host has an in-cluster service account")
	}
	if err := run(without("")); err == nil || !strings.Contains(err.Error(), "node plugin needs the in-cluster Kubernetes API") {
		t.Fatalf("service address without a service account: %v", err)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused node plugin created its endpoint: %v", err)
	}
	// A listener that exists already is not the refused plugin's: run never reached Serve,
	// which removes and recreates it.
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := run(without("--kubelet-inventory")); err == nil {
		t.Fatal("node plugin without an inventory started")
	}
	if c, err := net.Dial("unix", sock); err != nil {
		t.Fatalf("a refused startup replaced the endpoint's existing listener: %v", err)
	} else {
		_ = c.Close()
	}
}

// 79-U7b-9: the flag package stops at "--" and at the first non-flag word; every mode refuses
// to start with anything left unread, before dialing or reading any flag value, instead of
// running with the defaults of the flags it ignored.
func TestRunRefusesUnreadArguments(t *testing.T) {
	for _, args := range [][]string{
		{"node", "--node-id=fl-a", "extra", "--kubelet-root=/srv/kubelet"},
		{"node", "--node-id=fl-a", "--", "--kubelet-root=/srv/kubelet"},
		{"node", "--kubelet-root", "/srv/kubelet", "-"},
		{"controller", "--meta=127.0.0.1:1", "extra"},
		{"failover", "--", "--failover-authority-config=/etc/x"},
		{"fence-sign", "--config=/x", "extra", "--assert-physical-lockout"},
	} {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
			t.Fatalf("%q: %v", args, err)
		}
	}
	// A trailing "--" leaves nothing unread: the run gets past the check to its own refusal.
	if err := run([]string{"controller", "--"}); err == nil || !strings.Contains(err.Error(), "--meta, --cert, --key and --ca are required") {
		t.Fatalf("trailing --: %v", err)
	}
}
