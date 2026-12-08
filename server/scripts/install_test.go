package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRepairGeneratedPermissions(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux installer")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	script, err := os.ReadFile("install-server.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(script), "repair_generated_permissions() {\n")
	if !ok {
		t.Fatal("permission repair function not found")
	}
	body, _, ok = strings.Cut(body, "\n}\n")
	if !ok {
		t.Fatal("permission repair function end not found")
	}
	repair := "repair_generated_permissions() {\n" + body + "\n}\n" +
		`ROM_DIR="$1"; METADATA_DIR="${2-}"; SERVICE_USER="$(id -un)"; service_group="$(id -gn)"; repair_generated_permissions`
	run := func(root string, metadata ...string) ([]byte, error) {
		t.Helper()
		return exec.Command(bash, append([]string{"-euc", repair, "test", root}, metadata...)...).CombinedOutput()
	}
	t.Run("repairs exports without changing ROMs or symlink targets", func(t *testing.T) {
		root := t.TempDir()
		workspace := filepath.Join(root, "romsync-data", "snes", ".enrichment")
		if err := os.MkdirAll(workspace, 0755); err != nil {
			t.Fatal(err)
		}
		metadata := filepath.Join(workspace, "gamelist.xml")
		rom := filepath.Join(root, "game.sfc")
		outside := filepath.Join(t.TempDir(), "private")
		for _, name := range []string{metadata, rom, outside} {
			if err := os.WriteFile(name, []byte("preserve"), 0400); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(outside, filepath.Join(workspace, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(workspace, 0500); err != nil {
			t.Fatal(err)
		}
		if output, err := run(root); err != nil {
			t.Fatalf("repair: %v\n%s", err, output)
		}
		for name, want := range map[string]os.FileMode{workspace: 0700, metadata: 0600, rom: 0400, outside: 0400} {
			info, err := os.Stat(name)
			if err != nil || info.Mode().Perm() != want {
				t.Fatalf("%s: expected permissions %o, got %v (%v)", name, want, info, err)
			}
		}
		if output, err := run(root); err != nil {
			t.Fatalf("repeat repair: %v\n%s", err, output)
		}
		data, err := os.ReadFile(metadata)
		if err != nil || string(data) != "preserve" {
			t.Fatalf("existing metadata changed: %q (%v)", data, err)
		}
	})
	t.Run("rejects symlinked generated root", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(root, "romsync-data")); err != nil {
			t.Fatal(err)
		}
		output, err := run(root)
		if err == nil || !strings.Contains(string(output), "Refusing to change permissions through symlink") {
			t.Fatalf("symlink root accepted: %v\n%s", err, output)
		}
	})
	t.Run("repairs custom SSD directory only", func(t *testing.T) {
		root, metadata := t.TempDir(), t.TempDir()
		name := filepath.Join(metadata, "snes", ".enrichment", "gamelist.xml")
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("preserve"), 0400); err != nil {
			t.Fatal(err)
		}
		if output, err := run(root, metadata); err != nil {
			t.Fatalf("custom repair: %v\n%s", err, output)
		}
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("custom metadata not repaired: %v (%v)", info, err)
		}
		if _, err := os.Stat(filepath.Join(root, "romsync-data")); !os.IsNotExist(err) {
			t.Fatalf("custom repair touched ROM metadata path: %v", err)
		}
	})
}
