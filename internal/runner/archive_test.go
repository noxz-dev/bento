package runner

import (
	"archive/tar"
	"bytes"
	"io"
	"testing"

	"bento/internal/core"
)

func pack(t *testing.T, headers ...tar.Header) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, h := range headers {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(make([]byte, h.Size)); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	return &out
}

func TestAHostileArchiveIsRefused(t *testing.T) {
	for name, h := range map[string]tar.Header{
		"parent":           {Typeflag: tar.TypeReg, Name: "volume/../etc/passwd"},
		"beside":           {Typeflag: tar.TypeReg, Name: "volumes/x"},
		"absolute":         {Typeflag: tar.TypeReg, Name: "/volume/x"},
		"hard link":        {Typeflag: tar.TypeLink, Name: "volume/x", Linkname: "volume/../../etc/shadow"},
		"disk":             {Typeflag: tar.TypeBlock, Name: "volume/sda", Devmajor: 8},
		"character device": {Typeflag: tar.TypeChar, Name: "volume/mem", Devmajor: 1, Devminor: 1},
	} {
		if err := sift(io.Discard, pack(t, h)); !core.IsReason(err, core.ReasonInvalidRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnArchiveLosesTheRightsOfItsFiles(t *testing.T) {
	var out bytes.Buffer
	err := sift(&out, pack(t,
		tar.Header{Typeflag: tar.TypeDir, Name: "volume/", Mode: 0o2770, Uid: 70, Gid: 71},
		tar.Header{Typeflag: tar.TypeFifo, Name: "volume/pipe"},
		tar.Header{Typeflag: tar.TypeReg, Name: "volume/su", Mode: 0o6755, Uid: 70, Gid: 71, Size: 5, Uname: "root", PAXRecords: map[string]string{
			"SCHILY.xattr.security.capability": "all", "SCHILY.xattr.trusted.x": "y", "SCHILY.xattr.user.note": "kept"}},
		tar.Header{Typeflag: tar.TypeLink, Name: "volume/su2", Linkname: "volume/su", Mode: 0o4755},
	))
	if err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(&out)
	dir, _ := r.Next()
	if dir == nil || dir.Mode != 0o2770 || dir.Uid != 70 {
		t.Errorf("directory %+v", dir)
	}
	file, _ := r.Next()
	if file == nil || file.Name != "volume/su" || file.Mode != 0o755 || file.Uid != 70 || file.Gid != 71 || file.Uname != "" || file.Size != 5 ||
		len(file.PAXRecords) != 1 || file.PAXRecords["SCHILY.xattr.user.note"] != "kept" {
		t.Errorf("file %+v", file)
	}
	if link, _ := r.Next(); link == nil || link.Mode != 0o755 {
		t.Errorf("link %+v", link)
	}
	if _, err := r.Next(); err != io.EOF {
		t.Errorf("after the last one: %v", err)
	}
}
