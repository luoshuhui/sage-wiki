package extract

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestEpub(t *testing.T, entries map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "book.epub")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create epub: %v", err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return path
}

func TestExtractEpub_XHTMLChapter(t *testing.T) {
	xhtml := `<?xml version="1.0" encoding="utf-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
<head>
  <title>Ignored Head Title</title>
  <style>body { color: red; }</style>
  <script>console.log("ignored script");</script>
</head>
<body>
  <h1 class="title"><span>Chapter 1</span></h1>
  <p>Prime form 4<i>n</i>+1&nbsp;&mdash; inline text stays intact.</p>
  <div>Another block<br/>next line</div>
</body>
</html>`

	path := buildTestEpub(t, map[string]string{
		"OEBPS/ch01.xhtml": xhtml,
	})

	sc, err := Extract(path, "")
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	if strings.Contains(sc.Text, "Ignored Head Title") {
		t.Errorf("head title leaked into text: %s", sc.Text)
	}
	if strings.Contains(sc.Text, "color: red") {
		t.Errorf("style leaked into text: %s", sc.Text)
	}
	if strings.Contains(sc.Text, "ignored script") {
		t.Errorf("script leaked into text: %s", sc.Text)
	}
	if !strings.Contains(sc.Text, "Chapter 1") {
		t.Errorf("missing heading in text: %s", sc.Text)
	}
	if !strings.Contains(sc.Text, "4n+1") {
		t.Errorf("inline tag was split or dropped: %s", sc.Text)
	}
	if !strings.Contains(sc.Text, "\u2014") {
		t.Errorf("missing decoded mdash entity: %s", sc.Text)
	}
	if !strings.Contains(sc.Text, "Another block\nnext line") {
		t.Errorf("missing block/br line split: %s", sc.Text)
	}
}

func TestExtractEpub_ImageOnlyReturnsNoTextError(t *testing.T) {
	path := buildTestEpub(t, map[string]string{
		"OEBPS/cover.html": `<html><head><title>Cover</title></head><body><img src="cover.jpg"/></body></html>`,
	})

	_, err := Extract(path, "")
	if err == nil {
		t.Fatal("expected error for image-only epub, got nil")
	}
	if !strings.Contains(err.Error(), "no text content") {
		t.Errorf("expected 'no text content' error, got: %v", err)
	}
}
