package main

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flaminio/flaminio/pkg/pki"
)

// S11 of docs/issues/16: a life in days, or as a duration of 10 minutes or more.
func TestSignLife(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	if err := run([]string{"init", dir, "test"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, csr, err := pki.NewKeyAndCSR()
	if err != nil {
		t.Fatal(err)
	}
	const day = 24 * time.Hour
	for _, c := range []struct {
		args    string
		life    time.Duration
		refusal string
	}{
		{"", 30 * day, ""},
		{"--days 2", 2 * day, ""},
		{"--life 30m", 30 * time.Minute, ""},
		{"--life 10m", 10 * time.Minute, ""},
		{"--life 9m", 0, "at least 10m"},
		{"--life 0", 0, "at least 10m"},
		{"--life -1h", 0, "at least 10m"},
		{"--life x", 0, "invalid value"},
		{"--life 24h --days 1", 0, "exclude each other"},
		{"--life 0 --days 1", 0, "exclude each other"},
	} {
		args := append([]string{"sign", dir, "--id", pki.AdminID("lab", "ops"), "--client"}, strings.Fields(c.args)...)
		var out bytes.Buffer
		before := time.Now()
		err := run(args, bytes.NewReader(csr), &out)
		after := time.Now()
		if c.refusal != "" {
			if err == nil || !strings.Contains(err.Error(), c.refusal) || out.Len() != 0 {
				t.Errorf("%q: %v, %d bytes signed", c.args, err, out.Len())
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.args, err)
			continue
		}
		block, _ := pem.Decode(out.Bytes())
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		// A certificate's times are in whole seconds, cut down.
		if e := cert.NotAfter; e.Before(before.Add(c.life-time.Second)) || e.After(after.Add(c.life)) {
			t.Errorf("%q: NotAfter %v, want %v from %v", c.args, e, c.life, before)
		}
	}
}
