package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"math/rand/v2"
	"path/filepath"
	"testing"
)

func TestChecksumHashedWhileDownloading(t *testing.T) {
	data := make([]byte, 48<<20)
	for i := range data {
		data[i] = byte(rand.IntN(256))
	}
	sum := sha256.Sum256(data)
	s := slowServer(t, data, true)
	defer s.Close()
	dir := t.TempDir()
	d := runDownload(t, Options{URLs: []string{s.URL + "/f.bin"}, Dir: dir, Checksum: "sha256:" + hex.EncodeToString(sum[:])})
	v := d.View(true)
	if v.Status != StatusDone || v.Verify != "ok" {
		t.Fatalf("status %s, verify %q: %s", v.Status, v.Verify, v.Error)
	}
	checkFile(t, filepath.Join(dir, v.Filename), data)
	if !said(d, "hashed while downloading") {
		for _, e := range v.Events {
			t.Log(e.K, e.M)
		}
		t.Fatal("the checksum was computed after the download instead of during it")
	}
	for _, e := range v.Events {
		if e.K == "hash" {
			t.Log(e.M)
		}
	}
}

func TestPrehashCatchesCorruption(t *testing.T) {
	data := make([]byte, 8<<20)
	s := slowServer(t, data, false)
	defer s.Close()
	d := runDownload(t, Options{URLs: []string{s.URL + "/f.bin"}, Dir: t.TempDir(), Checksum: "sha256:" + hex.EncodeToString(make([]byte, 32))})
	if v := d.View(false); v.Status != StatusError || v.Verify != "mismatch" {
		t.Fatalf("a wrong checksum must fail: status %s, verify %q", v.Status, v.Verify)
	}
}
