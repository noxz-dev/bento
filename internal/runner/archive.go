package runner

import (
	"archive/tar"
	"errors"
	"io"
	"maps"
	"path"
	"strings"

	"bento/internal/core"
)

// sift copies the archive of a volume and lets only plain content through. An
// archive comes from another host, which may be in the wrong hands, and Docker
// unpacks it as root: a device, a file with rights of its own, or a name outside
// of the volume must not arrive here.
func sift(w io.Writer, r io.Reader) error {
	in, out := tar.NewReader(r), tar.NewWriter(w)
	refuse := func(h *tar.Header, why string) error {
		return core.Errorf(core.ReasonInvalidRequest, "the archive holds %q, %s", h.Name, why)
	}
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			return out.Close()
		}
		if err != nil {
			return err
		}
		if !inVolume(h.Name) {
			return refuse(h, "which is outside of the volume")
		}
		clean := &tar.Header{
			Typeflag: h.Typeflag, Name: h.Name, Linkname: h.Linkname, Size: h.Size, Mode: h.Mode & 0o7777,
			Uid: h.Uid, Gid: h.Gid, ModTime: h.ModTime, Format: tar.FormatPAX,
		}
		switch h.Typeflag {
		case tar.TypeReg:
		case tar.TypeDir, tar.TypeSymlink: // a link is followed inside a container only
		case tar.TypeLink:
			if !inVolume(h.Linkname) {
				return refuse(h, "a link to outside of the volume")
			}
		case tar.TypeFifo:
			continue // it holds nothing
		default:
			return refuse(h, "which is neither a file, a directory nor a link")
		}
		if h.Typeflag != tar.TypeDir {
			// No program in a volume runs as somebody else. Docker gives a file the
			// mode of a hard link to it as well.
			clean.Mode &= 0o777
		}
		// Of the extended attributes only those that any user may set.
		clean.PAXRecords = maps.Clone(h.PAXRecords)
		maps.DeleteFunc(clean.PAXRecords, func(name, _ string) bool { return !strings.HasPrefix(name, "SCHILY.xattr.user.") })
		if err := out.WriteHeader(clean); err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			return err
		}
	}
}

func inVolume(name string) bool {
	name = strings.TrimSuffix(name, "/")
	return name == path.Clean(name) && (name == volumeName || strings.HasPrefix(name, volumeName+"/"))
}
