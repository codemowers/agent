package buildrun

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackExtractRoundTripSkipsGit(t *testing.T) {
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, ".git"), 0755)
	os.WriteFile(filepath.Join(src, ".git", "HEAD"), []byte("ref"), 0644)
	os.MkdirAll(filepath.Join(src, "app", "k8s"), 0755)
	os.WriteFile(filepath.Join(src, "app", "skaffold.yaml"), []byte("kind: Config"), 0644)
	os.Symlink("/etc/passwd", filepath.Join(src, "app", "link"))
	var buf bytes.Buffer
	if err := Pack(src, &buf); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := Extract(&buf, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "app", "skaffold.yaml")); err != nil || string(b) != "kind: Config" {
		t.Fatal(err)
	}
	for _, missing := range []string{".git", "app/link"} {
		if _, err := os.Lstat(filepath.Join(dst, missing)); !os.IsNotExist(err) {
			t.Fatalf("%s extracted", missing)
		}
	}
}

func TestExtractRejectsEscapesAndLinks(t *testing.T) {
	for _, header := range []tar.Header{
		{Name: "../outside", Typeflag: tar.TypeReg, Mode: 0644},
		{Name: "/abs", Typeflag: tar.TypeReg, Mode: 0644},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
	} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		h := header
		tw.WriteHeader(&h)
		tw.Close()
		gz.Close()
		if err := Extract(&buf, t.TempDir()); err == nil || !strings.Contains(err.Error(), "source archive") {
			t.Fatalf("%s: %v", header.Name, err)
		}
	}
}
