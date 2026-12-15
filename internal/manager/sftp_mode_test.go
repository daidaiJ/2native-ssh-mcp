package manager

import (
	"os"
	"testing"

	"github.com/pkg/sftp"
)

func TestNewFileMode(t *testing.T) {
	if got := newFileMode(false); got != 0o600 {
		t.Fatalf("new non-executable file mode = %04o, want 0600", got)
	}
	if got := newFileMode(true); got != 0o755 {
		t.Fatalf("new executable file mode = %04o, want 0755", got)
	}
}

func TestIsSFTPNotExist(t *testing.T) {
	if !isSFTPNotExist(os.ErrNotExist) {
		t.Fatal("os.ErrNotExist must classify as missing")
	}
	if !isSFTPNotExist(&sftp.StatusError{Code: uint32(sftp.ErrSSHFxNoSuchFile)}) {
		t.Fatal("SSH_FX_NO_SUCH_FILE must classify as missing")
	}
	if isSFTPNotExist(&sftp.StatusError{Code: uint32(sftp.ErrSSHFxPermissionDenied)}) {
		t.Fatal("permission denied must not classify as missing")
	}
}
