package testkit

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

type TarEntrySpec struct {
	Name     string
	Typeflag byte
	Linkname string
	Mode     int64
	Body     []byte
}

func WriteTarGz(tb testing.TB, archivePath string, entries []TarEntrySpec) {
	tb.Helper()
	f, err := os.Create(archivePath)
	if err != nil {
		tb.Fatalf("create tar.gz %s: %v", archivePath, err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, ent := range entries {
		writeSingleTarGzEntry(tb, tw, ent)
	}
	if err := tw.Close(); err != nil {
		tb.Fatalf("close tar writer: %v", err)
	}
	if err := gw.Close(); err != nil {
		tb.Fatalf("close gzip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		tb.Fatalf("close tar.gz file: %v", err)
	}
}

func writeSingleTarGzEntry(tb testing.TB, tw *tar.Writer, ent TarEntrySpec) {
	tb.Helper()
	mode := ent.Mode
	if mode == 0 {
		mode = 0o644
		if ent.Typeflag == tar.TypeDir {
			mode = 0o755
		}
	}
	hdr := &tar.Header{
		Name:     ent.Name,
		Typeflag: ent.Typeflag,
		Linkname: ent.Linkname,
		Mode:     mode,
		Size:     int64(len(ent.Body)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		tb.Fatalf("write tar header %s: %v", ent.Name, err)
	}
	if len(ent.Body) > 0 {
		if _, err := tw.Write(ent.Body); err != nil {
			tb.Fatalf("write tar body %s: %v", ent.Name, err)
		}
	}
}

func HostAllowsFileSymlinks(tb testing.TB) bool {
	tb.Helper()
	probeDir := tb.TempDir()
	target := filepath.Join(probeDir, "target.txt")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		return false
	}
	return os.Symlink("target.txt", filepath.Join(probeDir, "link.txt")) == nil
}

func RequireFileSymlinks(tb testing.TB) {
	tb.Helper()
	if !HostAllowsFileSymlinks(tb) {
		tb.Skip("host environment does not permit unprivileged file symlinks")
	}
}
