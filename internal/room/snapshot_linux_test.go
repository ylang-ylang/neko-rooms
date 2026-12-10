//go:build linux

package room

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReflinkUnsupported(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "EOPNOTSUPP", err: unix.EOPNOTSUPP, want: true},
		{name: "EXDEV", err: unix.EXDEV, want: true},
		{name: "ENOTTY", err: unix.ENOTTY, want: true},
		{name: "EINVAL", err: unix.EINVAL, want: true},
		{name: "ENOSYS", err: unix.ENOSYS, want: true},
		{name: "EPERM", err: unix.EPERM, want: true},
		{name: "EAGAIN", err: unix.EAGAIN, want: true},
		{name: "EWOULDBLOCK", err: unix.EWOULDBLOCK, want: true},
		{name: "wrapped EAGAIN", err: fmt.Errorf("ficlone failed: %w", unix.EAGAIN), want: true},
		{name: "EIO", err: unix.EIO, want: false},
		{name: "ENOSPC", err: unix.ENOSPC, want: false},
		{name: "EACCES", err: unix.EACCES, want: false},
		{name: "other error", err: errors.New("unexpected"), want: false},
		{name: "nil", err: nil, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := reflinkUnsupported(tc.err); got != tc.want {
				t.Fatalf("reflinkUnsupported(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func stubCloneFile(t *testing.T, fn func(output, input *os.File) error) {
	t.Helper()
	prev := cloneFileFn
	cloneFileFn = fn
	t.Cleanup(func() {
		cloneFileFn = prev
	})
}

func TestCopySnapshotFileFallbackOnEAGAINPreservesContentAndMetadata(t *testing.T) {
	var cloneCalls int
	stubCloneFile(t, func(output, input *os.File) error {
		cloneCalls++
		return unix.EAGAIN
	})

	source, target := t.TempDir(), t.TempDir()
	// Exceed the 256 KiB copy buffer so the fallback loop runs multiple iterations.
	payload := make([]byte, 300*1024+137)
	for i := range payload {
		payload[i] = byte((i * 31) % 251)
	}
	srcPath := filepath.Join(source, "profile/Default/Cookies")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, payload, 0640); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000123, 0)
	if err := os.Chtimes(srcPath, stamp, stamp); err != nil {
		t.Fatal(err)
	}

	if err := snapshotTree(context.Background(), source, target); err != nil {
		t.Fatalf("snapshotTree failed on EAGAIN fallback: %v", err)
	}
	if cloneCalls != 1 {
		t.Fatalf("expected 1 cloneFile attempt, got %d", cloneCalls)
	}

	dstPath := filepath.Join(target, "profile/Default/Cookies")
	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read copied file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("copied payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}

	before, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Fatal("snapshot unexpectedly shared an inode with source")
	}
	if after.Mode() != before.Mode() {
		t.Fatalf("mode mismatch: got %v, want %v", after.Mode(), before.Mode())
	}
	if !after.ModTime().Equal(stamp) {
		t.Fatalf("mtime mismatch: got %v, want %v", after.ModTime(), stamp)
	}
	beforeStat := before.Sys().(*syscall.Stat_t)
	afterStat := after.Sys().(*syscall.Stat_t)
	if beforeStat.Uid != afterStat.Uid || beforeStat.Gid != afterStat.Gid {
		t.Fatalf("ownership mismatch: got %d:%d, want %d:%d", afterStat.Uid, afterStat.Gid, beforeStat.Uid, beforeStat.Gid)
	}
}

func TestCopySnapshotFileFallbackTruncatesAndRewindsAfterPartialClone(t *testing.T) {
	tests := []struct {
		name         string
		payload      []byte
		partialWrite []byte
		consumeInput int
	}{
		{
			name:         "partial prefix and shifted offsets",
			payload:      []byte("the quick brown fox jumps over the lazy dog"),
			partialWrite: []byte("STALE-PREFIX"),
			consumeInput: 10,
		},
		{
			name:         "partial write longer than source",
			payload:      []byte("short-payload"),
			partialWrite: bytes.Repeat([]byte("X"), 4096),
			consumeInput: 4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stubCloneFile(t, func(output, input *os.File) error {
				if _, err := output.Write(tc.partialWrite); err != nil {
					return err
				}
				if tc.consumeInput > 0 {
					scratch := make([]byte, tc.consumeInput)
					if _, err := input.Read(scratch); err != nil {
						return err
					}
				}
				return unix.EINVAL
			})

			dir := t.TempDir()
			srcPath := filepath.Join(dir, "src")
			dstPath := filepath.Join(dir, "dst")
			if err := os.WriteFile(srcPath, tc.payload, 0600); err != nil {
				t.Fatal(err)
			}

			input, err := os.Open(srcPath)
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()

			output, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}

			copyErr := copySnapshotFile(context.Background(), output, input)
			closeErr := output.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				t.Fatalf("copySnapshotFile failed: %v", err)
			}

			got, err := os.ReadFile(dstPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tc.payload) {
				t.Fatalf("copied bytes mismatch: got %q (%d bytes), want %q (%d bytes)", got, len(got), tc.payload, len(tc.payload))
			}
		})
	}
}

func TestCopySnapshotFileFailsFastOnNonFallbackError(t *testing.T) {
	for _, wantErr := range []error{unix.EIO, unix.ENOSPC} {
		t.Run(wantErr.Error(), func(t *testing.T) {
			stubCloneFile(t, func(output, input *os.File) error {
				return wantErr
			})

			dir := t.TempDir()
			srcPath := filepath.Join(dir, "src")
			dstPath := filepath.Join(dir, "dst")
			if err := os.WriteFile(srcPath, []byte("must-not-be-copied"), 0600); err != nil {
				t.Fatal(err)
			}

			input, err := os.Open(srcPath)
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()

			output, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}

			err = copySnapshotFile(context.Background(), output, input)
			_ = output.Close()
			if !errors.Is(err, wantErr) {
				t.Fatalf("copySnapshotFile error = %v, want %v", err, wantErr)
			}

			got, readErr := os.ReadFile(dstPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(got) != 0 {
				t.Fatalf("expected empty destination after non-fallback error, got %d bytes", len(got))
			}
		})
	}
}
