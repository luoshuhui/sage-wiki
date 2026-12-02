package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPDFExtractorForPath_LongestPrefixAndBoundary(t *testing.T) {
	projectDir := t.TempDir()
	cfg := &Config{
		Sources: []Source{
			{Path: "raw", PDFExtractor: "pdftotext"},
			{Path: "raw/papers", PDFExtractor: "mineru"},
			{Path: "/abs/books", PDFExtractor: "docling"},
		},
	}

	cases := []struct {
		path string
		want string
	}{
		{filepath.Join(projectDir, "raw", "a.pdf"), "pdftotext"},
		{filepath.Join(projectDir, "raw", "papers", "p1.pdf"), "mineru"},
		{filepath.Join(projectDir, "raw", "papers-old", "p2.pdf"), "pdftotext"},
		{"/abs/books/sub/guide.pdf", "docling"},
		{"/abs/books2/other.pdf", ""},
		{filepath.Join(projectDir, "unmatched", "x.pdf"), ""},
	}
	for _, tc := range cases {
		if got := cfg.PDFExtractorForPath(projectDir, tc.path); got != tc.want {
			t.Errorf("PDFExtractorForPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestResolvePDFExtractor_BuiltinsAndNamed(t *testing.T) {
	cfg := &Config{
		PDFExtractors: map[string]PDFExtractorConfig{
			"docling": {
				Command:       "/custom/docling",
				ArtifactsPath: "/models/docling",
				Device:        "cpu",
			},
			"mineru_remote": {
				Type:    "mineru",
				BaseURL: "http://10.0.0.2:8000",
				Tier:    "advanced",
				OCRMode: "ocr",
			},
		},
	}

	spec, ok := cfg.ResolvePDFExtractor("")
	if !ok || spec.Type != "pdftotext" {
		t.Fatalf("empty name resolved to (%+v, %v), want pdftotext", spec, ok)
	}

	spec, ok = cfg.ResolvePDFExtractor("docling")
	if !ok || spec.Type != "docling" || spec.Command != "/custom/docling" || spec.Device != "cpu" {
		t.Fatalf("docling resolved to (%+v, %v)", spec, ok)
	}

	spec, ok = cfg.ResolvePDFExtractor("mineru")
	if !ok || spec.Type != "mineru" {
		t.Fatalf("builtin mineru resolved to (%+v, %v)", spec, ok)
	}

	spec, ok = cfg.ResolvePDFExtractor("mineru_remote")
	if !ok || spec.Type != "mineru" || spec.BaseURL != "http://10.0.0.2:8000" || spec.Tier != "advanced" {
		t.Fatalf("mineru_remote resolved to (%+v, %v)", spec, ok)
	}

	if _, ok := cfg.ResolvePDFExtractor("nonexistent"); ok {
		t.Fatalf("expected nonexistent extractor to fail resolution")
	}
}

func TestValidate_PDFExtractors(t *testing.T) {
	base := func() *Config {
		return &Config{
			Version: 1,
			Project: "test",
			Output:  "wiki",
			Sources: []Source{{Path: "raw", Type: "auto"}},
			API:     APIConfig{Provider: "openai", APIKey: "sk-test"},
		}
	}

	t.Run("valid built-in and named config", func(t *testing.T) {
		c := base()
		c.Sources = []Source{
			{Path: "raw/a", PDFExtractor: "pdftotext"},
			{Path: "raw/b", PDFExtractor: "docling"},
			{Path: "raw/c", PDFExtractor: "mineru_gpu"},
		}
		c.PDFExtractors = map[string]PDFExtractorConfig{
			"docling":    {Device: "cpu", TimeoutSeconds: 600},
			"mineru_gpu": {Type: "mineru", BaseURL: "http://127.0.0.1:8000", Tier: "standard", OCRMode: "auto", TimeoutSeconds: 1800, PollIntervalSeconds: 2},
		}
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate() unexpected error: %v", err)
		}
	})

	t.Run("reject unknown source pdf_extractor", func(t *testing.T) {
		c := base()
		c.Sources = []Source{{Path: "raw", PDFExtractor: "marker"}}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "unknown extractor") {
			t.Fatalf("expected unknown extractor error, got %v", err)
		}
	})

	t.Run("reject invalid pdf_extractor type", func(t *testing.T) {
		c := base()
		c.PDFExtractors = map[string]PDFExtractorConfig{
			"custom": {Type: "unknown_engine"},
		}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "unknown value") {
			t.Fatalf("expected unknown type error, got %v", err)
		}
	})

	t.Run("reject invalid mineru tier", func(t *testing.T) {
		c := base()
		c.PDFExtractors = map[string]PDFExtractorConfig{
			"mineru": {Tier: "ultra"},
		}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "tier") {
			t.Fatalf("expected tier error, got %v", err)
		}
	})

	t.Run("reject invalid mineru ocr_mode", func(t *testing.T) {
		c := base()
		c.PDFExtractors = map[string]PDFExtractorConfig{
			"mineru": {OCRMode: "force"},
		}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "ocr_mode") {
			t.Fatalf("expected ocr_mode error, got %v", err)
		}
	})

	t.Run("reject negative timeout", func(t *testing.T) {
		c := base()
		c.PDFExtractors = map[string]PDFExtractorConfig{
			"docling": {TimeoutSeconds: -1},
		}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "timeout_seconds") {
			t.Fatalf("expected timeout_seconds error, got %v", err)
		}
	})
}
