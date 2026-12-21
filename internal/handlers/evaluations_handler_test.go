package handlers

import "testing"

func TestTailoredCvFile(t *testing.T) {
	const pdf = "/app/storage/uploads/tailored/cv21-job77.pdf"
	const docxType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

	cases := []struct {
		name, format       string
		wantPath, wantType string
		wantDisposition    string
		wantOK             bool
	}{
		{"default is the pdf", "", pdf, "application/pdf", "inline; filename=tailored-cv.pdf", true},
		{"pdf by name", "pdf", pdf, "application/pdf", "inline; filename=tailored-cv.pdf", true},
		{"docx sits next to the pdf", "docx", "/app/storage/uploads/tailored/cv21-job77.docx", docxType, "attachment; filename=tailored-cv.docx", true},
		{"format is case-insensitive", "DOCX", "/app/storage/uploads/tailored/cv21-job77.docx", docxType, "attachment; filename=tailored-cv.docx", true},
		{"unknown format is refused", "html", "", "", "", false},
		{"path tricks are not a format", "../../etc/passwd", "", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, contentType, disposition, ok := tailoredCvFile(pdf, tc.format)
			if path != tc.wantPath || contentType != tc.wantType || disposition != tc.wantDisposition || ok != tc.wantOK {
				t.Fatalf("tailoredCvFile(%q) = (%q, %q, %q, %v)", tc.format, path, contentType, disposition, ok)
			}
		})
	}

	// A stored path without the usual extension still maps to a sibling .docx.
	if path, _, _, _ := tailoredCvFile("/data/cv21-job77", "docx"); path != "/data/cv21-job77.docx" {
		t.Fatalf("extension-less path mapped to %q", path)
	}
}
