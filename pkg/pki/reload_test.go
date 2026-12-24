package pki

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var (
	metaID = NodeID("lab", "fl-a", "meta")
	ioID   = NodeID("lab", "fl-b", "io")
)

// made is a pair of files' contents.
type made struct {
	cert, key []byte
	serial    *big.Int
}

// newPair is a pair for ids, for both usages at 127.0.0.1, with any validity.
func newPair(t *testing.T, ca *CA, from, to time.Time, ids ...string) made {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), NotBefore: from, NotAfter: to,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	for _, id := range ids {
		u, err := url.Parse(id)
		if err != nil {
			t.Fatal(err)
		}
		tmpl.URIs = append(tmpl.URIs, u)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, key.Public(), ca.Key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return made{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), tmpl.SerialNumber}
}

// fresh is a pair valid from now for an hour.
func fresh(t *testing.T, ca *CA, ids ...string) made {
	t.Helper()
	return newPair(t, ca, time.Now().Add(-time.Minute), time.Now().Add(time.Hour), ids...)
}

func newTestCA(t *testing.T) *CA {
	t.Helper()
	ca, err := NewCA("test", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// put replaces path by a rename, as a renewer does; nil content removes it.
func put(t *testing.T, path string, content []byte) {
	t.Helper()
	if content == nil {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path+".new", content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func (f Files) install(t *testing.T, m made) {
	t.Helper()
	put(t, f.Key, m.key)
	put(t, f.Cert, m.cert)
}

// installed writes a pair and the CA bundle in a directory of their own.
func installed(t *testing.T, ca *CA, m made) Files {
	t.Helper()
	dir := t.TempDir()
	f := Files{Cert: filepath.Join(dir, "x.crt"), Key: filepath.Join(dir, "x.key"), CA: filepath.Join(dir, "ca.crt")}
	f.install(t, m)
	put(t, f.CA, ca.CertPEM())
	return f
}

func watch(t *testing.T, f Files) *Pair {
	t.Helper()
	p, err := f.Watch(t.Context(), "test")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// server answers one byte to each connection whose handshake succeeds, then echoes.
type server struct {
	addr  string
	peers chan accepted
}

type accepted struct {
	state tls.ConnectionState
	err   error
}

func listen(t *testing.T, cfg *tls.Config) *server {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s := &server{addr: ln.Addr().String(), peers: make(chan accepted, 16)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				tc := c.(*tls.Conn)
				err := tc.Handshake()
				s.peers <- accepted{tc.ConnectionState(), err}
				if err != nil {
					return
				}
				if _, err := c.Write([]byte("k")); err == nil {
					_, _ = io.Copy(c, c)
				}
			}()
		}
	}()
	return s
}

// dial connects and waits for the server's byte, so that the server has accepted the client's
// certificate and its session tickets, if any, have arrived.
func (s *server) dial(t *testing.T, cfg *tls.Config) (*tls.Conn, accepted, error) {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", s.addr, cfg)
	if err == nil {
		t.Cleanup(func() { c.Close() })
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, err = io.ReadFull(c, make([]byte, 1))
	}
	return c, <-s.peers, err
}

// serials connects once, and returns the serials that the server and the client showed.
func (s *server) serials(t *testing.T, cfg *tls.Config) (srv, cli *big.Int) {
	t.Helper()
	c, peer, err := s.dial(t, cfg)
	if err != nil || peer.err != nil {
		t.Fatalf("handshake: client %v, server %v", err, peer.err)
	}
	return c.ConnectionState().PeerCertificates[0].SerialNumber, peer.state.PeerCertificates[0].SerialNumber
}

func wantSerials(t *testing.T, what string, s *server, cfg *tls.Config, srv, cli made) {
	t.Helper()
	if gs, gc := s.serials(t, cfg); gs.Cmp(srv.serial) != 0 || gc.Cmp(cli.serial) != 0 {
		t.Fatalf("%s: serials %x and %x, want %x and %x", what, gs, gc, srv.serial, cli.serial)
	}
}

func wantRefused(t *testing.T, what string, s *server, cfg *tls.Config, reason string) {
	t.Helper()
	_, peer, err := s.dial(t, cfg)
	if err == nil {
		t.Fatalf("%s: accepted", what)
	}
	if text := err.Error() + "; " + errText(peer.err); !strings.Contains(text, reason) {
		t.Fatalf("%s: refused for %q, want %q", what, text, reason)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestRenewalBothSides(t *testing.T) {
	ca := newTestCA(t)
	srv, cli := fresh(t, ca, metaID), fresh(t, ca, ioID)
	sf, cf := installed(t, ca, srv), installed(t, ca, cli)
	sp, cp := watch(t, sf), watch(t, cf)
	s, ccfg := listen(t, sp.ServerConfig()), cp.ClientConfig()
	open, _, err := s.dial(t, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	wantSerials(t, "at the start", s, ccfg, srv, cli)

	srv2, cli2 := fresh(t, ca, metaID), fresh(t, ca, ioID)
	sf.install(t, srv2)
	wantSerials(t, "installed, not read", s, ccfg, srv, cli)
	sp.Reload(time.Now())
	wantSerials(t, "the server renewed", s, ccfg, srv2, cli)
	cf.install(t, cli2)
	cp.Reload(time.Now())
	wantSerials(t, "both renewed", s, ccfg, srv2, cli2)

	// The connection made before both renewals goes on.
	if _, err := open.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(open, make([]byte, 1)); err != nil {
		t.Fatalf("a connection did not outlive the renewals: %v", err)
	}
}

func TestUnusablePairKeepsTheOld(t *testing.T) {
	ca := newTestCA(t)
	now := time.Now()
	good := func() made { return fresh(t, ca, ioID) }
	inter := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Cert.Raw})
	for name, bad := range map[string]func() made{
		"mismatch":                func() made { a, b := good(), good(); return made{a.cert, b.key, nil} },
		"no certificate":          func() made { m := good(); m.cert = nil; return m },
		"no key":                  func() made { m := good(); m.key = nil; return m },
		"certificate cut":         func() made { m := good(); m.cert = m.cert[:len(m.cert)/2]; return m },
		"key cut":                 func() made { m := good(); m.key = m.key[:len(m.key)/2]; return m },
		"chain cut":               func() made { m := good(); m.cert = append(m.cert, inter[:len(inter)/2]...); return m },
		"chain cut in its marker": func() made { m := good(); m.cert = append(m.cert, "-----BEG"...); return m },
		"empty":                   func() made { return made{[]byte{}, []byte{}, nil} },
		"not valid yet":           func() made { return newPair(t, ca, now.Add(time.Minute), now.Add(time.Hour), ioID) },
		"expired":                 func() made { return newPair(t, ca, now.Add(-time.Hour), now.Add(-time.Second), ioID) },
		"another identity": func() made {
			return fresh(t, ca, NodeID("lab", "fl-c", "io"))
		},
		"one more identity": func() made { return fresh(t, ca, ioID, metaID) },
		"no identity":       func() made { return fresh(t, ca) },
	} {
		t.Run(name, func(t *testing.T) {
			srv, cli := fresh(t, ca, metaID), good()
			cf := installed(t, ca, cli)
			cp := watch(t, cf)
			s := listen(t, watch(t, installed(t, ca, srv)).ServerConfig())
			ccfg := cp.ClientConfig()
			cf.install(t, bad())
			for range 3 {
				cp.Reload(now)
				wantSerials(t, "refused", s, ccfg, srv, cli)
			}
			next := good()
			if name == "no certificate" || name == "no key" {
				put(t, cf.Cert, []byte{}) // so that install finds a file whatever is missing
			}
			cf.install(t, next)
			cp.Reload(now)
			wantSerials(t, "then a usable one", s, ccfg, srv, next)
		})
	}
}

// A pair installed before it is valid is taken once it is, with no new file.
func TestNotValidYetIsTakenLater(t *testing.T) {
	ca := newTestCA(t)
	now := time.Now()
	f := installed(t, ca, fresh(t, ca, ioID))
	p := watch(t, f)
	next := newPair(t, ca, now.Add(time.Minute), now.Add(time.Hour), ioID)
	f.install(t, next)
	p.Reload(now)
	if p.current.Load().Leaf.SerialNumber.Cmp(next.serial) == 0 {
		t.Fatal("took a pair that is not valid yet")
	}
	p.Reload(now.Add(2 * time.Minute))
	if p.current.Load().Leaf.SerialNumber.Cmp(next.serial) != 0 {
		t.Fatal("did not take the pair once it was valid")
	}
}

// A process starts with an expired pair; its peers refuse it until it is renewed, each side in
// turn, on the same listener and client configuration (S5, S7).
func TestExpiredPeerRefused(t *testing.T) {
	ca := newTestCA(t)
	now := time.Now()
	expired := func(id string) made { return newPair(t, ca, now.Add(-time.Hour), now.Add(-time.Minute), id) }

	srv, cf := fresh(t, ca, metaID), installed(t, ca, expired(ioID))
	s, cp := listen(t, watch(t, installed(t, ca, srv)).ServerConfig()), watch(t, cf)
	ccfg := cp.ClientConfig()
	wantRefused(t, "an expired client", s, ccfg, "expired")
	cli := fresh(t, ca, ioID)
	cf.install(t, cli)
	cp.Reload(now)
	wantSerials(t, "the client renewed", s, ccfg, srv, cli)

	sf := installed(t, ca, expired(metaID))
	sp := watch(t, sf)
	s = listen(t, sp.ServerConfig())
	wantRefused(t, "an expired server", s, ccfg, "expired")
	sf.install(t, srv)
	sp.Reload(now)
	wantSerials(t, "the server renewed", s, ccfg, srv, cli)
}

// The checks of a peer are the same after a reload, after a refused one, and whatever happens
// to the CA bundle's file (S6).
func TestChecksUnchanged(t *testing.T) {
	ca, other := newTestCA(t), newTestCA(t)
	srv, cli := fresh(t, ca, metaID), fresh(t, ca, ioID)
	sf, cf := installed(t, ca, srv), installed(t, ca, cli)
	sp, cp := watch(t, sf), watch(t, cf)
	s, ccfg := listen(t, sp.ServerConfig()), cp.ClientConfig()

	// Strangers trust the CA, so that only the check of their own certificate can fail.
	stranger := watch(t, installed(t, ca, fresh(t, other, ioID))).ClientConfig()
	noCert := ccfg.Clone()
	noCert.GetClientCertificate = nil
	old := ccfg.Clone()
	old.MinVersion, old.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	otherServer := listen(t, watch(t, installed(t, ca, fresh(t, other, metaID))).ServerConfig())
	oldCfg := sp.ServerConfig()
	oldCfg.MinVersion, oldCfg.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	oldServer := listen(t, oldCfg)

	check := func(when string) {
		t.Helper()
		wantSerials(t, when, s, ccfg, srv, cli)
		wantRefused(t, when+": a client of another CA", s, stranger, "unknown authority")
		wantRefused(t, when+": no client certificate", s, noCert, "didn't provide a certificate")
		wantRefused(t, when+": a TLS 1.2 client", s, old, "protocol version")
		wantRefused(t, when+": a server of another CA", otherServer, ccfg, "unknown authority")
		wantRefused(t, when+": a TLS 1.2 server", oldServer, ccfg, "protocol version")
	}
	reload := func() { sp.Reload(time.Now()); cp.Reload(time.Now()) }
	check("at the start")
	srv, cli = fresh(t, ca, metaID), fresh(t, ca, ioID)
	sf.install(t, srv)
	cf.install(t, cli)
	reload()
	check("after a reload")
	put(t, sf.CA, other.CertPEM())
	put(t, cf.CA, other.CertPEM())
	put(t, sf.Key, []byte("not a key"))
	put(t, cf.Key, []byte("not a key"))
	reload()
	reload()
	check("after a refused reload")
}

func TestStartWithoutPair(t *testing.T) {
	ca := newTestCA(t)
	for name, spoil := range map[string]func(*testing.T, Files){
		"no certificate": func(t *testing.T, f Files) { put(t, f.Cert, nil) },
		"no key":         func(t *testing.T, f Files) { put(t, f.Key, nil) },
		"no CA":          func(t *testing.T, f Files) { put(t, f.CA, nil) },
		"empty CA":       func(t *testing.T, f Files) { put(t, f.CA, []byte{}) },
		"mismatch":       func(t *testing.T, f Files) { put(t, f.Key, fresh(t, ca, ioID).key) },
	} {
		t.Run(name, func(t *testing.T) {
			f := installed(t, ca, fresh(t, ca, ioID))
			spoil(t, f)
			// Nothing to end the watch: goleak finds one left by a failed start.
			if p, err := f.Watch(context.Background(), "test"); err == nil || p != nil {
				t.Fatalf("started: %v %v", p, err)
			}
		})
	}
}

// The watcher reads the files every ReloadInterval, and ends with its context: the bubble's
// clock is not the machine's, and it fails if a goroutine is left.
func TestWatchPicksUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := newTestCA(t)
		f := installed(t, ca, fresh(t, ca, ioID))
		ctx, cancel := context.WithCancel(t.Context())
		p, err := f.Watch(ctx, "test")
		if err != nil {
			t.Fatal(err)
		}
		inUse := func(m made) bool { return p.current.Load().Leaf.SerialNumber.Cmp(m.serial) == 0 }
		for range 3 {
			next := fresh(t, ca, ioID)
			f.install(t, next)
			time.Sleep(ReloadInterval - time.Second)
			synctest.Wait()
			if inUse(next) {
				t.Fatal("read before the interval")
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if !inUse(next) {
				t.Fatal("not picked up after the interval")
			}
		}
		cancel()
		synctest.Wait()
		late := fresh(t, ca, ioID)
		f.install(t, late)
		time.Sleep(3 * ReloadInterval)
		if inUse(late) {
			t.Fatal("still watched after its context ended")
		}
	})
}

// Each side against a peer that resumes: every handshake is a full one (S6). Without
// SessionTicketsDisabled the first half fails; a ClientSessionCache would fail the second.
func TestNoResumption(t *testing.T) {
	ca := newTestCA(t)
	sf, cf := installed(t, ca, fresh(t, ca, metaID)), installed(t, ca, fresh(t, ca, ioID))
	sp, cp := watch(t, sf), watch(t, cf)
	fileServer, err := sf.ServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	fileClient, err := cf.ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	caching := func(c *tls.Config) *tls.Config {
		c = c.Clone()
		c.ClientSessionCache = tls.NewLRUClientSessionCache(8)
		return c
	}
	tickets := sp.ServerConfig()
	tickets.SessionTicketsDisabled = false
	for _, c := range []struct {
		name           string
		server, client *tls.Config
		resumed        bool
	}{
		{"two peers that resume", tickets, caching(cp.ClientConfig()), true}, // the test sees a resumption
		{"Pair.ServerConfig", sp.ServerConfig(), caching(cp.ClientConfig()), false},
		{"Files.ServerConfig", fileServer, caching(cp.ClientConfig()), false},
		{"Pair.ClientConfig", tickets, cp.ClientConfig(), false},
		{"Files.ClientConfig", tickets, fileClient, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := listen(t, c.server)
			for i := range 2 {
				conn, _, err := s.dial(t, c.client)
				if err != nil {
					t.Fatal(err)
				}
				if got := conn.ConnectionState().DidResume; got != (c.resumed && i == 1) {
					t.Fatalf("connection %d: resumed %v", i, got)
				}
			}
		})
	}
}

func TestVerifyMeta(t *testing.T) {
	ca := newTestCA(t)
	cp := watch(t, installed(t, ca, fresh(t, ca, ioID)))
	if cp.TrustDomain() != "lab" || cp.files.TrustDomain() != "lab" {
		t.Fatalf("trust domains %q and %q", cp.TrustDomain(), cp.files.TrustDomain())
	}
	// A command takes the certificate that Files.ClientConfig takes, text after it included.
	noted := fresh(t, ca, ioID)
	noted.cert = append(noted.cert, "a note\n"...)
	if td := installed(t, ca, noted).TrustDomain(); td != "lab" {
		t.Fatalf("trust domain %q", td)
	}
	cfg := cp.ClientConfig()
	cfg.VerifyConnection = VerifyMeta(cp.TrustDomain())
	for _, c := range []struct {
		name, refusal string
		ids           []string
	}{
		{"meta", "", []string{metaID}},
		{"any node's meta", "", []string{NodeID("lab", "fl-w", "meta")}},
		{"io", ioID + " is not the metadata service", []string{ioID}},
		{"admin", AdminID("lab", "meta") + " is not the metadata service", []string{AdminID("lab", "meta")}},
		{"another trust domain", `trust domain "other"`, []string{NodeID("other", "fl-a", "meta")}},
		{"two identities", "2 URI SANs", []string{metaID, ioID}},
		{"none", "0 URI SANs", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := fresh(t, ca, c.ids...)
			s := listen(t, watch(t, installed(t, ca, srv)).ServerConfig())
			if c.refusal != "" {
				wantRefused(t, c.name, s, cfg, c.refusal)
				return
			}
			if got, _ := s.serials(t, cfg); got.Cmp(srv.serial) != 0 {
				t.Fatalf("serial %x", got)
			}
		})
	}

	// A certificate that no chain verified proves nothing.
	block, _ := pem.Decode(fresh(t, ca, metaID).cert)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyMeta("lab")(tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}); err == nil {
		t.Fatal("accepted a certificate that was not verified")
	}

	// A client without one identity has no trust domain, and accepts no server.
	for _, ids := range [][]string{nil, {metaID, ioID}} {
		p := watch(t, installed(t, ca, fresh(t, ca, ids...)))
		if p.TrustDomain() != "" || p.files.TrustDomain() != "" {
			t.Fatalf("%v: trust domains %q and %q", ids, p.TrustDomain(), p.files.TrustDomain())
		}
		none := p.ClientConfig()
		none.VerifyConnection = VerifyMeta(p.TrustDomain())
		wantRefused(t, "a client with no trust domain", listen(t, watch(t, installed(t, ca, fresh(t, ca, metaID))).ServerConfig()), none, "trust domain")
	}
}

// Text before and between the certificates of a chain, and blank lines after it, are no cut.
func TestChainWithText(t *testing.T) {
	ca := newTestCA(t)
	f := installed(t, ca, fresh(t, ca, ioID))
	p := watch(t, f)
	next := fresh(t, ca, ioID)
	next.cert = slices.Concat([]byte("the leaf\n"), next.cert, []byte("its issuer\n"), ca.CertPEM(), []byte("\n \n"))
	f.install(t, next)
	p.Reload(time.Now())
	if got := p.current.Load(); got.Leaf.SerialNumber.Cmp(next.serial) != 0 || len(got.Certificate) != 2 {
		t.Fatal("refused a whole chain")
	}
	watch(t, f)
}

// A start takes a pair whose chain is cut short, as it always did (S7), and then says so once.
func TestStartWithCutChain(t *testing.T) {
	ca := newTestCA(t)
	first := fresh(t, ca, ioID)
	first.cert = append(first.cert, ca.CertPEM()[:100]...)
	f := installed(t, ca, first)
	lines := logLines(t)
	p := watch(t, f)
	for range 3 {
		p.Reload(time.Now())
	}
	got := lines()
	if len(got) != 2 || got[0]["msg"] != "certificate picked up" || got[1]["msg"] != "certificate refused" ||
		got[1]["reason"] != f.Cert+" is cut short" {
		t.Fatalf("logged %v", got)
	}
	next := fresh(t, ca, ioID)
	f.install(t, next)
	p.Reload(time.Now())
	if p.current.Load().Leaf.SerialNumber.Cmp(next.serial) != 0 {
		t.Fatal("the whole pair was not taken")
	}
}

// logLines captures what slog says; its function returns the lines since its last call.
func logLines(t *testing.T) func() []map[string]any {
	var buf bytes.Buffer
	old, flags := slog.Default(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(old)
		log.SetOutput(os.Stderr)
		log.SetFlags(flags)
	})
	return func() []map[string]any {
		t.Helper()
		var out []map[string]any
		for d := json.NewDecoder(&buf); d.More(); {
			var line map[string]any
			if err := d.Decode(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		buf.Reset()
		return out
	}
}

func TestRotationLogs(t *testing.T) {
	lines := logLines(t)
	want := func(what string, messages ...string) []map[string]any {
		t.Helper()
		got := lines()
		var have []string
		for _, l := range got {
			have = append(have, l["msg"].(string))
			if l["use"] != "test" {
				t.Fatalf("%s: use %v", what, l["use"])
			}
		}
		if !slices.Equal(have, messages) {
			t.Fatalf("%s: logged %q, want %q", what, have, messages)
		}
		return got
	}
	ca := newTestCA(t)
	// Certificates hold whole seconds. The pair in use lives 12 hours, 11 of them ahead.
	now := time.Now().Truncate(time.Second)
	long := func(id string) made { return newPair(t, ca, now.Add(-time.Hour), now.Add(11*time.Hour), id) }
	first := long(ioID)
	f := installed(t, ca, first)
	p := watch(t, f)
	l := want("the start", "certificate picked up")[0]
	if l["identity"] != ioID || l["serial"] != first.serial.Text(16) || l["not_after"] != now.Add(11*time.Hour).UTC().Format(time.RFC3339) {
		t.Fatalf("picked up: %v", l)
	}
	reload := func(at time.Time, n int) {
		for range n {
			p.Reload(at)
		}
	}
	reload(now, 3)
	want("the same files")

	// One file of each, then both: only the pick-up.
	second := long(ioID)
	put(t, f.Key, second.key)
	reload(now, 1)
	put(t, f.Cert, second.cert)
	reload(now, 1)
	if l := want("a renewal read halfway", "certificate picked up")[0]; l["serial"] != second.serial.Text(16) {
		t.Fatalf("picked up: %v", l)
	}

	// Halves that change at every read are never logged; one that stays is, once.
	for range 3 {
		put(t, f.Key, long(ioID).key)
		reload(now, 1)
	}
	want("another half at each read")
	reload(now, 1)
	l = want("the same half twice", "certificate refused")[0]
	if reason, _ := l["reason"].(string); l["cert"] != f.Cert || !strings.Contains(reason, "does not match") {
		t.Fatalf("refused: %v", l)
	}
	reload(now, 5)
	want("and again")

	// A refusal of a whole pair is logged at once, and again for another reason or pair.
	early := newPair(t, ca, now.Add(time.Hour), now.Add(2*time.Hour), ioID)
	f.install(t, early)
	reload(now, 4)
	if l := want("not valid yet", "certificate refused")[0]; !strings.Contains(l["reason"].(string), "not valid before") {
		t.Fatalf("refused: %v", l)
	}
	reload(now.Add(2*time.Hour), 4)
	if l := want("the same pair, expired", "certificate refused")[0]; !strings.Contains(l["reason"].(string), "expired at") {
		t.Fatalf("refused: %v", l)
	}
	for range 2 {
		f.install(t, long(metaID))
		reload(now, 4)
		if l := want("another identity", "certificate refused")[0]; !strings.Contains(l["reason"].(string), metaID) {
			t.Fatalf("refused: %v", l)
		}
	}

	// The life of the pair in use, while the refused one stays: a third of 12 hours left at 7
	// hours from now, a twelfth is an hour.
	at := func(h, m int) time.Time { return now.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	reload(at(7, 0), 2)
	want("a third left")
	for h := 7; h < 11; h++ {
		reload(at(h, 1), 3)
		if l := want("under a third left", "certificate expires soon")[0]; l["level"] != "WARN" || l["serial"] != second.serial.Text(16) {
			t.Fatalf("expires soon: %v", l)
		}
		reload(at(h, 59), 3)
		want("before the next twelfth")
	}
	reload(at(11, 0), 3)
	want("expired", "certificate expired")
	reload(at(20, 0), 3)
	want("still expired")

	// A renewal starts over.
	third := newPair(t, ca, at(19, 0), at(31, 0), ioID)
	f.install(t, third)
	reload(at(20, 0), 3)
	want("renewed", "certificate picked up")
	reload(at(31, 0), 2)
	want("expired again", "certificate expired")

	// A clock set back from far ahead does not silence what is due later.
	reload(at(20, 0), 2)
	want("the clock set back")
	reload(at(27, 1), 2)
	want("under a third left again", "certificate expires soon")
	reload(at(30, 1), 2)
	want("the clock ahead, not past the expiry", "certificate expires soon")
	reload(at(28, 1), 2)
	want("set back within the last third")
	reload(at(29, 1), 2)
	want("the next twelfth", "certificate expires soon")
	reload(at(20, 0), 2)
	want("set back again")
	reload(at(27, 1), 2)
	want("and under a third left", "certificate expires soon")
	reload(at(31, 0), 2)
	want("expired once more", "certificate expired")

	// A process that starts with an expired pair says so.
	watch(t, installed(t, ca, newPair(t, ca, now.Add(-time.Hour), now.Add(-time.Minute), ioID)))
	want("an expired pair at the start", "certificate picked up", "certificate expired")
}
