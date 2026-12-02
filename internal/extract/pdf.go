package extract

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ledongthuc/pdf"
	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/log"
)

const defaultPDFToTextTimeout = 60 * time.Second

// extractPDF extracts text from a PDF file using the built-in pdftotext backend.
func extractPDF(path, sourceType string) (*SourceContent, error) {
	return extractPDFBuiltin(context.Background(), path, sourceType, config.PDFExtractorConfig{Type: "pdftotext"})
}

// extractPDFBuiltin tries pdftotext (poppler) first for better font/encoding support,
// falling back to the pure Go library if pdftotext is unavailable or produces empty text.
// Context cancellation is propagated immediately without falling back.
func extractPDFBuiltin(ctx context.Context, path, sourceType string, spec config.PDFExtractorConfig) (*SourceContent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	timeout := defaultPDFToTextTimeout
	if spec.TimeoutSeconds > 0 {
		timeout = time.Duration(spec.TimeoutSeconds) * time.Second
	}

	text, err := extractPDFPoppler(ctx, path, spec.Command, spec.Args, timeout)
	if err != nil {
		return nil, err
	}
	if text != "" {
		return &SourceContent{
			Path:          path,
			Type:          orDefaultType(sourceType, "paper"),
			Text:          text,
			ExtractEngine: "pdftotext",
		}, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return extractPDFGoWithContext(ctx, path, sourceType)
}

// extractPDFPoppler uses pdftotext (poppler) for extraction.
// Returns a non-nil error only when the caller's context is cancelled.
func extractPDFPoppler(ctx context.Context, path, command string, extraArgs []string, timeout time.Duration) (string, error) {
	if command == "" {
		command = "pdftotext"
	}
	pdftotext, err := exec.LookPath(command)
	if err != nil {
		return "", nil
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := make([]string, 0, len(extraArgs)+3)
	args = append(args, extraArgs...)
	args = append(args, "--", path, "-")

	cmd := exec.CommandContext(runCtx, pdftotext, args...)
	configureCancelableCmd(cmd)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", nil
	}

	return strings.TrimSpace(string(out)), nil
}

// extractPDFGo uses the pure Go PDF library.
// extractPDFGo recovers library panics into errors (P2-5 fuzz finding:
// the ledongthuc/pdf library panics on malformed input in many shapes —
// "malformed PDF", "unexpected keyword", EOF — so message-matching is
// fragile). All panics are recovered AND logged at Warn (nothing is
// silent; a bug in our own code remains visible in logs).
func extractPDFGo(path, sourceType string) (*SourceContent, error) {
	return extractPDFGoWithContext(context.Background(), path, sourceType)
}

func extractPDFGoWithContext(ctx context.Context, path, sourceType string) (_ *SourceContent, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Warn("extract pdf: recovered library panic", "path", path, "panic", r)
			err = fmt.Errorf("extract pdf: malformed input (library panic): %v", r)
		}
	}()

	// Open ourselves and pass the reader: pdf.Open can PANIC internally
	// after os.Open succeeds — then our defer never ran and the handle
	// leaked (Windows TempDir cleanup fails on the open handle).
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("extract pdf: open: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("extract pdf: stat: %w", err)
	}
	r, err := pdf.NewReader(f, fi.Size())
	if err != nil {
		return nil, fmt.Errorf("extract pdf: open: %w", err)
	}

	var text strings.Builder
	numPages := r.NumPage()

	for i := 1; i <= numPages; i++ {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		page := r.Page(i)
		if page.V.IsNull() {
			continue
		}

		content, err := page.GetPlainText(nil)
		if err != nil {
			continue
		}
		text.WriteString(content)
		text.WriteString("\n\n")
	}

	extracted := strings.TrimSpace(text.String())
	if extracted == "" {
		return nil, fmt.Errorf("extract pdf: no text content in %s (scanned PDF or images only)", path)
	}

	return &SourceContent{
		Path:          path,
		Type:          orDefaultType(sourceType, "paper"),
		Text:          extracted,
		ExtractEngine: "pdf-go",
	}, nil
}
