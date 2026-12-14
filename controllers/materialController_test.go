package controllers

import (
	"archive/zip"
	"bytes"
	"mime/multipart"
	"net/textproto"
	"path/filepath"
	"testing"
)

func createTestFileHeader(t *testing.T, filename string, content []byte) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
	part, err := writer.CreatePart(h)
	if err != nil {
		t.Fatalf("CreatePart failed: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	reader := multipart.NewReader(&body, writer.Boundary())
	form, err := reader.ReadForm(10 << 20)
	if err != nil {
		t.Fatalf("ReadForm failed: %v", err)
	}
	t.Cleanup(func() { _ = form.RemoveAll() })
	return form.File["file"][0]
}

func createTestZipBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip Create failed: %v", err)
		}
		if _, err := w.Write([]byte(data)); err != nil {
			t.Fatalf("zip Write failed: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close failed: %v", err)
	}
	return buf.Bytes()
}

func TestMaterialFileValidation(t *testing.T) {
	validPPTX := createTestZipBytes(t, map[string]string{
		"[Content_Types].xml": "<Types></Types>",
		"ppt/slides/slide1.xml": "<p:sld/>",
	})
	zipSlipPPTX := createTestZipBytes(t, map[string]string{
		"[Content_Types].xml": "<Types></Types>",
		"../../evil.txt":       "bad",
	})

	tests := []struct {
		name     string
		filename string
		content  []byte
		wantErr  bool
		wantType string
	}{
		{"valid pdf", "notes.pdf", []byte("%PDF-1.7\n..."), false, "pdf"},
		{"valid jpg", "diagram.jpg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00}, false, "jpg"},
		{"valid ppt", "slides.ppt", []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1, 0x00}, false, "ppt"},
		{"valid pptx", "slides.pptx", validPPTX, false, "pptx"},
		{"spoofed pdf", "fake.pdf", []byte("<script>alert(1)</script>"), true, ""},
		{"disallowed html", "page.html", []byte("<html></html>"), true, ""},
		{"zip slip pptx", "bad.pptx", zipSlipPPTX, true, ""},
		{"empty file", "empty.pdf", []byte{}, true, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fh := createTestFileHeader(t, tc.filename, tc.content)
			spec, _, err := validateMaterialFile(fh)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, err)
			}
			if spec.fileType != tc.wantType {
				t.Fatalf("got fileType %q, want %q", spec.fileType, tc.wantType)
			}
		})
	}
}

func TestMaterialPathSafety(t *testing.T) {
	base := filepath.Join(t.TempDir(), "materials")

	if _, err := resolveSafeMaterialPath(base, "abc123.pdf"); err != nil {
		t.Fatalf("expected valid path, got error: %v", err)
	}

	badNames := []string{"../secret.pdf", "../../etc/passwd", "sub/file.pdf", "", ".", ".."}
	for _, name := range badNames {
		if _, err := resolveSafeMaterialPath(base, name); err == nil {
			t.Fatalf("expected error for unsafe name %q, got nil", name)
		}
	}

	got := sanitizeDownloadFilename(`../bad"name\r\n.pdf`)
	if got != `badnamern.pdf` {
		t.Fatalf("unexpected sanitized filename: %q", got)
	}
}
