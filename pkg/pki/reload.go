package pki

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ReloadInterval is how often a watched pair's files are read.
const ReloadInterval = 15 * time.Second

// Pair is a certificate and its key that follow their files (ADR 0013): a renewer replaces the
// files, and later handshakes present the new pair. The identity and the CA bundle are those of
// the start. A pair that cannot be used is refused, and the one in use kept.
type Pair struct {
	files    Files
	use      string
	identity []string // the start leaf's URI SANs, sorted
	domain   string
	pool     *x509.CertPool
	current  atomic.Pointer[tls.Certificate] // what handshakes present; its Leaf is set

	mu       sync.Mutex // guards what follows; no handshake takes it
	inUse    contents   // current's
	last     contents   // the previous read's
	logged   refusal    // the last one logged since a read refused nothing
	warnings int        // the warnings due so far in current's life, all logged
	expired  bool       // current's expiry is logged
}

// contents tells two reads of a pair's files apart: a digest of each file, zero for one that
// could not be read.
type contents struct{ cert, key [sha256.Size]byte }

type refusal struct {
	contents contents
	reason   string
}

// errCutShort is a certificate file whose last block is not whole. Its leaf and key are usable.
var errCutShort = errors.New("is cut short")

// readPair reads the certificate and the key, which must be whole and match. With errCutShort the
// pair is returned too: a start takes it, as X509KeyPair does (S7).
func (f Files) readPair() (pair tls.Certificate, c contents, err error) {
	cert, certErr := os.ReadFile(f.Cert)
	if certErr == nil {
		c.cert = sha256.Sum256(cert)
	}
	key, keyErr := os.ReadFile(f.Key)
	if keyErr == nil {
		c.key = sha256.Sum256(key)
	}
	if err := cmp.Or(certErr, keyErr); err != nil {
		return pair, c, err
	}
	if pair, err = tls.X509KeyPair(cert, key); err != nil {
		return pair, c, err
	}
	if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
		return pair, c, err
	}
	// X509KeyPair ignores what follows the last whole block, such as a certificate cut short.
	// Text before a block is allowed.
	blocks, b, rest := 0, (*pem.Block)(nil), cert
	for {
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		blocks++
	}
	if blocks != bytes.Count(cert, []byte("-----BEGIN ")) || len(bytes.TrimSpace(rest)) != 0 {
		return pair, c, fmt.Errorf("%s %w", f.Cert, errCutShort)
	}
	return pair, c, nil
}

// Watch loads the pair and the CA bundle, and then reads the pair's files every ReloadInterval
// until ctx ends. use names the pair in the logs.
func (f Files) Watch(ctx context.Context, use string) (*Pair, error) {
	loaded, c, err := f.readPair()
	if err != nil && !errors.Is(err, errCutShort) {
		return nil, err
	}
	pool, err := f.loadCA()
	if err != nil {
		return nil, err
	}
	p := &Pair{files: f, use: use, identity: uriSANs(loaded.Leaf), domain: trustDomain(loaded.Leaf), pool: pool, last: c}
	p.mu.Lock()
	p.take(&loaded, c)
	p.checkLife(time.Now())
	p.mu.Unlock()
	go func() {
		tick := time.NewTicker(ReloadInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				p.Reload(time.Now())
			}
		}
	}()
	return p, nil
}

// Reload reads the files once, as of now: it takes the pair there if it is usable, else keeps
// the one in use and logs why, once for each pair and reason.
func (p *Pair) Reload(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	next, c, err := p.files.readPair()
	again := c == p.last
	p.last = c
	switch {
	case c == p.inUse && err == nil:
		p.logged = refusal{}
	case err != nil:
		// A renewer replaces one file after the other: one of each is refused, but logged only
		// when it stays. A pair in use since the start may be cut short: it is said, and kept.
		if again {
			p.refuse(c, err.Error())
		}
	case !slices.Equal(uriSANs(next.Leaf), p.identity):
		p.refuse(c, fmt.Sprintf("its identity is %q, not %q",
			strings.Join(uriSANs(next.Leaf), ","), strings.Join(p.identity, ",")))
	case now.Before(next.Leaf.NotBefore):
		p.refuse(c, "not valid before "+stamp(next.Leaf.NotBefore))
	case !now.Before(next.Leaf.NotAfter):
		p.refuse(c, "expired at "+stamp(next.Leaf.NotAfter))
	default:
		p.take(&next, c)
	}
	p.checkLife(now)
}

// take makes pair the one in use: certificate, chain and key as one value.
func (p *Pair) take(pair *tls.Certificate, c contents) {
	p.current.Store(pair)
	p.inUse, p.logged, p.warnings, p.expired = c, refusal{}, 0, false
	slog.Info("certificate picked up", p.attrs()...)
}

func (p *Pair) refuse(c contents, reason string) {
	if r := (refusal{c, reason}); r != p.logged {
		p.logged = r
		slog.Warn("certificate refused", "use", p.use, "cert", p.files.Cert, "reason", reason)
	}
}

// checkLife warns when less than a third of the life of the pair in use is left, again every
// twelfth of the life, and says once that it has expired. A clock set back makes what it had
// logged too early due again.
func (p *Pair) checkLife(now time.Time) {
	leaf := p.current.Load().Leaf
	life, left := leaf.NotAfter.Sub(leaf.NotBefore), leaf.NotAfter.Sub(now)
	if left <= 0 {
		if !p.expired {
			p.expired = true
			slog.Error("certificate expired", p.attrs()...)
		}
		return
	}
	p.expired = false
	due := 0
	if left < life/3 {
		due = 1 + int((life/3-left)/(life/12))
	}
	if due > p.warnings {
		slog.Warn("certificate expires soon", p.attrs()...)
	}
	p.warnings = due
}

func (p *Pair) attrs() []any {
	leaf := p.current.Load().Leaf
	return []any{"use", p.use, "identity", strings.Join(p.identity, ","),
		"serial", leaf.SerialNumber.Text(16), "not_after", stamp(leaf.NotAfter)}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// ServerConfig is Files.ServerConfig, with each handshake presenting the pair then in use.
func (p *Pair) ServerConfig() *tls.Config {
	cfg := serverConfig(p.pool)
	cfg.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return p.current.Load(), nil }
	return cfg
}

// ClientConfig is Files.ClientConfig, with each handshake presenting the pair then in use.
func (p *Pair) ClientConfig() *tls.Config {
	cfg := clientConfig(p.pool)
	cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return p.current.Load(), nil }
	return cfg
}

// TrustDomain is the trust domain of the pair's identity, or "" if it has none.
func (p *Pair) TrustDomain() string { return p.domain }

// TrustDomain is the trust domain of the certificate's identity, or "" if it has none.
func (f Files) TrustDomain() string {
	pair, err := tls.LoadX509KeyPair(f.Cert, f.Key) // as ClientConfig loads it
	if err != nil {
		return ""
	}
	return trustDomain(pair.Leaf)
}

func trustDomain(leaf *x509.Certificate) string {
	if len(leaf.URIs) != 1 {
		return ""
	}
	id, err := ParseID(leaf.URIs[0].String())
	if err != nil {
		return ""
	}
	return id.TrustDomain
}

func uriSANs(leaf *x509.Certificate) []string {
	ids := make([]string, 0, len(leaf.URIs))
	for _, u := range leaf.URIs {
		ids = append(ids, u.String())
	}
	slices.Sort(ids)
	return ids
}

// VerifyMeta is a metadata client's tls.Config.VerifyConnection: besides the CA and the address,
// the server must be some node's metadata service in trustDomain.
func VerifyMeta(trustDomain string) func(tls.ConnectionState) error {
	return func(state tls.ConnectionState) error {
		id, err := PeerIdentity(state, trustDomain)
		if err != nil {
			return err
		}
		if id.Node == "" || id.Component != "meta" {
			return fmt.Errorf("%s is not the metadata service", id)
		}
		return nil
	}
}
