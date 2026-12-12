package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestScannerUnavailableInputDirectoryIsRetryable(t *testing.T) {
	// An ordinary file cannot host the scanner's temporary input directory.
	t.Setenv("TMPDIR", writePrivate(t, "not-a-directory", []byte("occupied")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // Even if input setup regresses, no command can start.
	raw, err := (&pythonScanner{}).Scan(ctx, captureFixture(), testIdentity)
	var failureInfo *failure
	if !errors.As(err, &failureInfo) || failureInfo.code != "scanner_input_failed" || !failureInfo.transient || len(raw) != 0 {
		t.Fatalf("want retryable input failure with no report, got %v and %d bytes", err, len(raw))
	}
}

func TestScannerBufferBoundsWhileCopying(t *testing.T) {
	buffer := &boundedBuffer{limit: 8}
	// Expose only Read so io.Copy uses the same destination methods as a pipe.
	copyText := func(s string) (int64, error) {
		return io.Copy(buffer, io.LimitReader(strings.NewReader(s), int64(len(s))))
	}
	for _, part := range []string{"abc", "defgh"} {
		if n, err := copyText(part); err != nil || n != int64(len(part)) || buffer.overflow {
			t.Fatalf("copy %q: accepted=%d overflow=%t err=%v", part, n, buffer.overflow, err)
		}
	}
	if n, err := copyText("!"); err == nil || n != 0 || !buffer.overflow || buffer.buf.String() != "abcdefgh" {
		t.Fatalf("extra byte: accepted=%d retained=%q overflow=%t err=%v", n, buffer.buf.String(), buffer.overflow, err)
	}
}
