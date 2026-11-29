package lab

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveEVMBinRespectsOperatingSystemExecutableRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evm.exe")
	if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}

	resolved, err := ResolveEVMBin(path)
	if runtime.GOOS == "windows" {
		if err != nil {
			t.Fatalf("Windows executable path should not require Unix execute bits: %v", err)
		}
		if resolved != path {
			t.Fatalf("resolved path = %q, want %q", resolved, path)
		}
		return
	}

	if err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("non-executable Unix file should be rejected, got path=%q err=%v", resolved, err)
	}
}
