package backup

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/mythicalltd/feathernest/internal/config"
)

func newStore(t *testing.T) *Store {
	c := config.Default()
	c.System.BackupDirectory = t.TempDir()
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWriteOpenRoundTrip(t *testing.T) {
	s := newStore(t)
	payload := strings.Repeat("INSERT INTO t VALUES (1);\n", 1000)
	res, err := s.Write(context.Background(), "inst", "b1", "sql.gz", func(w io.Writer) error {
		_, err := io.WriteString(w, payload)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Size == 0 || len(res.Checksum) != 64 || res.Location != "local" {
		t.Fatalf("unexpected result %+v", res)
	}
	if err := s.VerifyLocal("inst", "b1", "sql.gz", res.Checksum); err != nil {
		t.Fatal(err)
	}
	rc, err := s.Open(context.Background(), "inst", "b1", "sql.gz", res.Checksum)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || string(got) != payload {
		t.Fatalf("round trip mismatch (err %v)", err)
	}
}

func TestChecksumMismatchIsDetected(t *testing.T) {
	s := newStore(t)
	res, err := s.Write(context.Background(), "inst", "b1", "sql.gz", func(w io.Writer) error {
		_, err := io.WriteString(w, strings.Repeat("x", 4096))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Repeat("0", len(res.Checksum))
	if err := s.VerifyLocal("inst", "b1", "sql.gz", bad); err == nil {
		t.Fatal("VerifyLocal must report a mismatch")
	}
	rc, _ := s.Open(context.Background(), "inst", "b1", "sql.gz", bad)
	if _, err := io.ReadAll(rc); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("streaming read must fail on mismatch, got %v", err)
	}
}

func TestFailedDumpLeavesNoFile(t *testing.T) {
	s := newStore(t)
	_, err := s.Write(context.Background(), "inst", "b2", "sql.gz", func(w io.Writer) error {
		_, _ = io.WriteString(w, "partial")
		return io.ErrUnexpectedEOF
	})
	if err == nil {
		t.Fatal("expected the producer error")
	}
	if _, err := os.Stat(s.Path("inst", "b2", "sql.gz")); !os.IsNotExist(err) {
		t.Fatal("a failed dump must not leave an archive behind")
	}
	if _, err := os.Stat(s.Path("inst", "b2", "sql.gz") + ".part"); !os.IsNotExist(err) {
		t.Fatal("a failed dump must not leave a partial file behind")
	}
}
