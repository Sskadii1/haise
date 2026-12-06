package nodeproto

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

func buildTestTarGz(t *testing.T, writeEntries func(tw *tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	writeEntries(tw)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProtocolValidationRejectsVersionMismatchAndMalformed(t *testing.T) {
	req := RegisterRequest{
		ProtocolVersion: "haise.node.v0",
		EnrollmentToken: "enr-1234567890",
		NodeName:        "worker-1",
		Role:            domain.NodeRoleWorker,
	}
	if err := req.Validate(); !errors.Is(err, ErrProtocolVersionMismatch) {
		t.Fatalf("expected ErrProtocolVersionMismatch, got %v", err)
	}

	req.ProtocolVersion = ProtocolVersion
	req.NodeName = "../evil"
	if err := req.Validate(); !errors.Is(err, ErrMalformedRequest) {
		t.Fatalf("expected ErrMalformedRequest for unsafe node name, got %v", err)
	}

	req.NodeName = "worker-1"
	req.Role = domain.NodeRoleEphemeralColab
	if err := req.Validate(); !errors.Is(err, ErrMalformedRequest) {
		t.Fatalf("expected ErrMalformedRequest for unpermitted role, got %v", err)
	}

	hb := HeartbeatRequest{
		ProtocolVersion: ProtocolVersion,
		NodeID:          "node-1",
		Status:          "revoked",
	}
	if err := hb.Validate(); !errors.Is(err, ErrMalformedRequest) {
		t.Fatalf("expected runner self-declaring revoked status to fail, got %v", err)
	}

	poll := PollWorkRequest{
		ProtocolVersion: ProtocolVersion,
		NodeID:          "node-1",
		RequestID:       "req-1",
		FreeSlots:       9,
	}
	if err := poll.Validate(); !errors.Is(err, ErrMalformedRequest) {
		t.Fatalf("expected out-of-range free_slots to fail, got %v", err)
	}

	resReq := AssignmentResultRequest{
		ProtocolVersion: ProtocolVersion,
		NodeID:          "node-1",
		LeaseToken:      1,
		AttemptNumber:   1,
		BaselineCommit:  strings.Repeat("a", 40),
		Status:          "SUCCEEDED",
		ArtifactHash:    "badhash",
		DiffHash:        strings.Repeat("b", 64),
		ArtifactBytes:   DefaultMaxArtifactBytes + 1,
		Manifest: &domain.ArtifactManifest{
			Version:   ArtifactManifestVersion,
			CreatedAt: time.Now().UTC(),
		},
	}
	if err := resReq.Validate(); !errors.Is(err, ErrMalformedRequest) {
		t.Fatalf("expected invalid sha256 artifact_hash to fail, got %v", err)
	}
	resReq.ArtifactHash = strings.Repeat("c", 64)
	if err := resReq.Validate(); !errors.Is(err, ErrArtifactTooLarge) {
		t.Fatalf("expected ErrArtifactTooLarge when ArtifactBytes exceeds limit, got %v", err)
	}
}

func TestExtractSafeTarGzAcceptsCleanAndRejectsAttacks(t *testing.T) {
	// Clean extraction succeeds.
	cleanBytes := buildTestTarGz(t, func(tw *tar.Writer) {
		data := []byte("package foo\n")
		_ = tw.WriteHeader(&tar.Header{Name: "pkg/foo.go", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(data)
	})
	destClean := t.TempDir()
	files, err := ExtractSafeTarGz(bytes.NewReader(cleanBytes), destClean, 1024*1024, 100)
	if err != nil {
		t.Fatalf("clean tar.gz extraction failed: %v", err)
	}
	if len(files) != 1 || files[0] != "pkg/foo.go" {
		t.Fatalf("unexpected extracted files: %v", files)
	}
	if b, err := os.ReadFile(filepath.Join(destClean, "pkg", "foo.go")); err != nil || string(b) != "package foo\n" {
		t.Fatalf("extracted file content mismatch: %v %q", err, string(b))
	}

	cases := []struct {
		name      string
		wantErr   error
		maxBytes  int64
		maxFiles  int
		buildFunc func(tw *tar.Writer)
	}{
		{
			name:    "path traversal dotdot",
			wantErr: ErrUnsafeArchive,
			buildFunc: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "../../etc/passwd", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("hi"))
			},
		},
		{
			name:    "absolute path",
			wantErr: ErrUnsafeArchive,
			buildFunc: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "/tmp/pwn", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("hi"))
			},
		},
		{
			name:    "backslash traversal",
			wantErr: ErrUnsafeArchive,
			buildFunc: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: `a\..\b`, Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("hi"))
			},
		},
		{
			name:    "symlink rejected",
			wantErr: ErrUnsafeArchive,
			buildFunc: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "link", Linkname: "/etc/shadow", Typeflag: tar.TypeSymlink})
			},
		},
		{
			name:    "hardlink rejected",
			wantErr: ErrUnsafeArchive,
			buildFunc: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "hard", Linkname: "foo.go", Typeflag: tar.TypeLink})
			},
		},
		{
			name:    "dot git rejected",
			wantErr: ErrUnsafeArchive,
			buildFunc: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: ".git/hooks/pre-commit", Mode: 0o755, Size: 2, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("sh"))
			},
		},
		{
			name:     "size bomb rejected",
			wantErr:  ErrArtifactTooLarge,
			maxBytes: 100,
			buildFunc: func(tw *tar.Writer) {
				data := bytes.Repeat([]byte("A"), 200)
				_ = tw.WriteHeader(&tar.Header{Name: "big.txt", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})
				_, _ = tw.Write(data)
			},
		},
		{
			name:     "max files exceeded",
			wantErr:  ErrArtifactTooLarge,
			maxFiles: 1,
			buildFunc: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("a"))
				_ = tw.WriteHeader(&tar.Header{Name: "b.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("b"))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := buildTestTarGz(t, tc.buildFunc)
			dest := t.TempDir()
			_, err := ExtractSafeTarGz(bytes.NewReader(raw), dest, tc.maxBytes, tc.maxFiles)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("%s: expected error %v, got %v", tc.name, tc.wantErr, err)
			}
		})
	}
}
