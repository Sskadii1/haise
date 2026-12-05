package nodeproto

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sskadii1/haise/internal/execsec"
)

// ExtractSafeTarGz unpacks a gzipped tar stream strictly within destDir, rejecting traversal paths,
// symlinks, hardlinks, device nodes, and decompressed payloads exceeding maxTotalBytes or maxFiles.
func ExtractSafeTarGz(r io.Reader, destDir string, maxTotalBytes int64, maxFiles int) ([]string, error) {
	if strings.TrimSpace(destDir) == "" {
		return nil, fmt.Errorf("%w: empty destination directory", ErrMalformedRequest)
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = DefaultMaxArchiveBytes
	}
	if maxFiles <= 0 {
		maxFiles = DefaultMaxArchiveFiles
	}

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid dest dir: %v", ErrUnsafeArchive, err)
	}
	if err := os.MkdirAll(absDest, 0o750); err != nil {
		return nil, err
	}
	canonDest, err := filepath.EvalSymlinks(absDest)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve dest dir: %v", ErrUnsafeArchive, err)
	}

	gzr, err := gzip.NewReader(io.LimitReader(r, maxTotalBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gzip archive: %v", ErrUnsafeArchive, err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	var totalBytes int64
	var filesCount int
	var extracted []string

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: corrupt tar entry: %v", ErrUnsafeArchive, err)
		}

		filesCount++
		if filesCount > maxFiles {
			return nil, fmt.Errorf("%w: archive entry count exceeds max %d", ErrArtifactTooLarge, maxFiles)
		}

		name := hdr.Name
		if name == "" || strings.ContainsRune(name, '\x00') || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") || strings.Contains(name, "\\") {
			return nil, fmt.Errorf("%w: unsafe entry path %q", ErrUnsafeArchive, name)
		}
		cleanSlash := strings.TrimPrefix(name, "./")
		if cleanSlash == "." || cleanSlash == "" {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return nil, fmt.Errorf("%w: non-directory root entry %q", ErrUnsafeArchive, name)
		}
		for _, seg := range strings.Split(cleanSlash, "/") {
			if seg == ".." || seg == ".git" {
				return nil, fmt.Errorf("%w: forbidden path segment %q in %q", ErrUnsafeArchive, seg, name)
			}
		}

		switch hdr.Typeflag {
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue
		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return nil, fmt.Errorf("%w: forbidden tar entry type %q for %q", ErrUnsafeArchive, string(hdr.Typeflag), name)
		case tar.TypeDir:
			canonTarget, _, vErr := execsec.ValidateWorkspaceSubpath(canonDest, cleanSlash, true)
			if vErr != nil {
				return nil, fmt.Errorf("%w: %v", ErrUnsafeArchive, vErr)
			}
			if err := os.MkdirAll(canonTarget, 0o755); err != nil {
				return nil, err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || hdr.Size > maxTotalBytes-totalBytes {
				return nil, fmt.Errorf("%w: decompressed size exceeds limit %d bytes", ErrArtifactTooLarge, maxTotalBytes)
			}
			canonTarget, relClean, vErr := execsec.ValidateWorkspaceSubpath(canonDest, cleanSlash, false)
			if vErr != nil {
				return nil, fmt.Errorf("%w: %v", ErrUnsafeArchive, vErr)
			}
			parent := filepath.Dir(canonTarget)
			if err := os.MkdirAll(parent, 0o755); err != nil {
				return nil, err
			}
			mode := os.FileMode(hdr.Mode) & 0o755
			if mode == 0 {
				mode = 0o644
			}
			outF, err := os.OpenFile(canonTarget, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return nil, err
			}
			rem := maxTotalBytes - totalBytes
			n, copyErr := io.Copy(outF, io.LimitReader(tr, rem+1))
			closeErr := outF.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			if n > rem || n != hdr.Size {
				_ = os.Remove(canonTarget)
				if n > rem {
					return nil, fmt.Errorf("%w: uncompressed stream exceeds limit %d bytes", ErrArtifactTooLarge, maxTotalBytes)
				}
				return nil, fmt.Errorf("%w: truncated or mismatched entry size for %q", ErrUnsafeArchive, name)
			}
			totalBytes += n
			extracted = append(extracted, filepath.ToSlash(relClean))
		default:
			return nil, fmt.Errorf("%w: unsupported tar entry type %q", ErrUnsafeArchive, string(hdr.Typeflag))
		}
	}
	return extracted, nil
}
