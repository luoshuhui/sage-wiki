package extract

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// extractEpub extracts text from an EPUB file (ZIP containing XHTML chapters).
func extractEpub(path, sourceType string) (*SourceContent, error) {
	r, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("extract epub: %w", err)
	}
	defer r.Close()

	var text strings.Builder
	budget := newZipBudget()
	chapterNum := 0

	for _, f := range r.File {
		ext := strings.ToLower(filepath.Ext(f.Name))
		if ext != ".xhtml" && ext != ".html" && ext != ".htm" {
			continue
		}

		rc, br, err := budget.open(path, f)
		if err != nil {
			var zle *ZipLimitError
			if errors.As(err, &zle) {
				return nil, err
			}
			continue
		}

		content := extractHTMLText(br)
		rc.Close()

		if br.exceeded {
			return nil, budget.limitError(path, f.Name)
		}
		budget.charge(int64(f.UncompressedSize64), br.n)

		if content != "" {
			chapterNum++
			text.WriteString(fmt.Sprintf("\n--- Chapter %d (%s) ---\n", chapterNum, filepath.Base(f.Name)))
			text.WriteString(content)
			text.WriteString("\n")
		}
	}

	extracted := strings.TrimSpace(text.String())
	if extracted == "" {
		return nil, fmt.Errorf("extract epub: no text content in %s", filepath.Base(path))
	}

	return &SourceContent{
		Path: path,
		Type: orDefaultType(sourceType, "article"),
		Text: extracted,
	}, nil
}

func isBlockTag(name string) bool {
	switch name {
	case "p", "div", "br", "hr", "li", "tr",
		"h1", "h2", "h3", "h4", "h5", "h6",
		"blockquote", "pre", "section", "article", "dt", "dd":
		return true
	}
	return false
}

func isSkipTag(name string) bool {
	return name == "head" || name == "script" || name == "style"
}

// extractHTMLText extracts readable text from XHTML/HTML EPUB chapters.
func extractHTMLText(r io.Reader) string {
	decoder := xml.NewDecoder(r)
	decoder.Strict = false
	decoder.AutoClose = xml.HTMLAutoClose
	decoder.Entity = xml.HTMLEntity
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil
	}

	var buf strings.Builder
	skipDepth := 0

	for {
		tok, err := decoder.Token()
		if err != nil {
			break
		}

		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			if isSkipTag(name) {
				skipDepth++
				continue
			}
			if skipDepth == 0 && isBlockTag(name) {
				buf.WriteByte('\n')
			}
		case xml.EndElement:
			name := strings.ToLower(t.Name.Local)
			if isSkipTag(name) {
				if skipDepth > 0 {
					skipDepth--
				}
				continue
			}
			if skipDepth > 0 {
				continue
			}
			if isBlockTag(name) {
				buf.WriteByte('\n')
			} else if name == "td" || name == "th" {
				buf.WriteByte(' ')
			}
		case xml.CharData:
			if skipDepth == 0 {
				buf.Write(t)
			}
		}
	}

	lines := strings.Split(buf.String(), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, "\n")
}
