package batocera

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func installFixture(t *testing.T) (string, string, []string) {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	userdata := filepath.Join(base, "userdata")
	clients := filepath.Join(repo, "clients", "batocera")
	bin := filepath.Join(base, "bin")
	for _, directory := range []string{clients, bin, filepath.Join(userdata, "roms")} {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"install.sh", "romsync"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		writeExecutable(t, filepath.Join(clients, name), strings.ReplaceAll(string(data), "/userdata", userdata))
	}
	writeExecutable(t, filepath.Join(bin, "go"), `#!/bin/sh
if [ "$1" = env ]; then echo amd64; exit 0; fi
[ "$CGO_ENABLED" = 0 ] && [ "$GOOS" = linux ] && [ "$GOARCH" = amd64 ] || exit 1
while [ "$#" -gt 0 ]; do
  if [ "$1" = -o ]; then shift; output=$1; break; fi
  shift
done
cat > "$output" <<'CLIENT'
#!/bin/sh
[ "$1" = enroll ] || exit 1
printf '%s\n' "$*" > "$FIXTURE/enrollment"
mkdir -p "$FIXTURE/userdata/system/romsync-batocera"
printf 'original-token\n' > "$FIXTURE/userdata/system/romsync-batocera/client.json"
CLIENT
chmod +x "$output"
`)
	writeExecutable(t, filepath.Join(bin, "batocera-services"), `#!/bin/sh
case "$1" in
  enable) echo "$2" > "$FIXTURE/enabled" ;;
  list) [ -f "$FIXTURE/enabled" ] && printf '%s;*\n' "$(cat "$FIXTURE/enabled")" ;;
esac
`)
	writeExecutable(t, filepath.Join(bin, "start-stop-daemon"), `#!/bin/sh
echo "$*" >> "$FIXTURE/daemon-calls"
if [ "$1" = --status ] && [ -f "$FIXTURE/status-not-ready" ]; then
  rm "$FIXTURE/status-not-ready"
  exit 1
fi
exit 0
`)
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FIXTURE="+base)
	return repo, userdata, env
}

func writeExecutable(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0755); err != nil {
		t.Fatal(err)
	}
}

func runScript(t *testing.T, env []string, name string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = env
	return cmd.CombinedOutput()
}

func TestInstallerEnrollsAndPreservesCredentials(t *testing.T) {
	repo, userdata, env := installFixture(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(userdata), "status-not-ready"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	installer := filepath.Join(repo, "clients", "batocera", "install.sh")
	output, err := runScript(t, env, installer, "--server", "grpc.example.com:443", "--name", "Arcade")
	if err != nil {
		t.Fatalf("first install: %v\n%s", err, output)
	}
	config := filepath.Join(userdata, "system", "romsync-batocera", "client.json")
	enrollment := filepath.Join(filepath.Dir(userdata), "enrollment")
	initial, err := os.ReadFile(enrollment)
	if err != nil || !strings.Contains(string(initial), "-server grpc.example.com:443 -name Arcade") {
		t.Fatalf("enrollment = %q, %v", initial, err)
	}
	output, err = runScript(t, env, installer, "--server", "other.example.com:443")
	if err != nil {
		t.Fatalf("second install: %v\n%s", err, output)
	}
	token, err := os.ReadFile(config)
	if err != nil || string(token) != "original-token\n" {
		t.Fatalf("token = %q, %v", token, err)
	}
	after, err := os.ReadFile(enrollment)
	if err != nil || string(after) != string(initial) {
		t.Fatalf("existing device was enrolled again: %q, %v", after, err)
	}
	if !strings.Contains(string(output), "enrollment options were not applied") {
		t.Fatalf("missing existing-config warning: %s", output)
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(userdata), "daemon-calls"))
	if err != nil || !strings.Contains(string(calls), "--stop") || !strings.Contains(string(calls), "--start") {
		t.Fatalf("service calls = %q, %v", calls, err)
	}
}

func TestInstallerRefusesLegacyHookWithoutChanges(t *testing.T) {
	repo, userdata, env := installFixture(t)
	legacy := filepath.Join(userdata, "system", "services", "custom_service")
	if err := os.MkdirAll(filepath.Dir(legacy), 0755); err != nil {
		t.Fatal(err)
	}
	content := "#!/bin/sh\n" + filepath.Join(userdata, "system", "romsync-batocera", "romsync-batocera") + " run &\n"
	writeExecutable(t, legacy, content)
	if err := os.WriteFile(filepath.Join(filepath.Dir(userdata), "enabled"), []byte("custom_service\n"), 0644); err != nil {
		t.Fatal(err)
	}
	installer := filepath.Join(repo, "clients", "batocera", "install.sh")
	output, err := runScript(t, env, installer, "--server", "grpc.example.com:443")
	if err == nil || !strings.Contains(string(output), "Remove the old romsync launch line") {
		t.Fatalf("install = %v, %s; expected legacy hook error", err, output)
	}
	after, err := os.ReadFile(legacy)
	if err != nil || string(after) != content {
		t.Fatalf("legacy hook changed: %q, %v", after, err)
	}
	if _, err := os.Stat(filepath.Join(userdata, "system", "romsync-batocera", "client.json")); !os.IsNotExist(err) {
		t.Fatalf("enrollment occurred despite legacy hook: %v", err)
	}
}

func TestInstallerAllowsDisabledLegacyService(t *testing.T) {
	repo, userdata, env := installFixture(t)
	legacy := filepath.Join(userdata, "system", "services", "custom_service")
	if err := os.MkdirAll(filepath.Dir(legacy), 0755); err != nil {
		t.Fatal(err)
	}
	content := filepath.Join(userdata, "system", "romsync-batocera", "romsync-batocera") + " run &\n"
	writeExecutable(t, legacy, content)
	installer := filepath.Join(repo, "clients", "batocera", "install.sh")
	output, err := runScript(t, env, installer, "--server", "grpc.example.com:443")
	if err != nil {
		t.Fatalf("install with disabled legacy service: %v\n%s", err, output)
	}
	after, err := os.ReadFile(legacy)
	if err != nil || string(after) != content {
		t.Fatalf("legacy service changed: %q, %v", after, err)
	}
}

func TestServiceStopDoesNotStartClient(t *testing.T) {
	repo, userdata, env := installFixture(t)
	service := filepath.Join(repo, "clients", "batocera", "romsync")
	output, err := runScript(t, env, service, "stop")
	if err != nil {
		t.Fatalf("stop service: %v\n%s", err, output)
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(userdata), "daemon-calls"))
	if err != nil || !strings.Contains(string(calls), "--stop") || strings.Contains(string(calls), "--start") {
		t.Fatalf("stop calls = %q, %v", calls, err)
	}
}

func TestServiceLifecycleWithStartStopDaemon(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Batocera services require Linux")
	}
	if _, err := exec.LookPath("start-stop-daemon"); err != nil {
		t.Skip("start-stop-daemon is not installed")
	}
	base := t.TempDir()
	userdata := filepath.Join(base, "userdata")
	directory := filepath.Join(userdata, "system", "romsync-batocera")
	if err := os.MkdirAll(directory, 0755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(base, "daemon.go")
	if err := os.WriteFile(source, []byte(`package main
	import ("fmt"; "os"; "os/signal"; "syscall")
	func main() {
	  fmt.Println("started")
	  c := make(chan os.Signal, 1)
	  signal.Notify(c, syscall.SIGTERM)
	  <-c
	}
	`), 0644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(directory, "romsync-batocera")
	build := exec.Command("go", "build", "-o", binary, source)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build test daemon: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(directory, "client.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("romsync")
	if err != nil {
		t.Fatal(err)
	}
	service := filepath.Join(base, "service")
	writeExecutable(t, service, strings.ReplaceAll(string(data), "/userdata", userdata))
	run := func(action string) error {
		output, err := exec.Command(service, action).CombinedOutput()
		if err != nil {
			t.Logf("%s: %s", action, output)
		}
		return err
	}
	t.Cleanup(func() {
		if err := run("stop"); err != nil {
			t.Errorf("cleanup daemon: %v", err)
		}
	})
	if err := run("start"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := run("start"); err != nil {
		t.Fatalf("duplicate start: %v", err)
	}
	if err := run("status"); err != nil {
		t.Fatalf("status: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := run("stop"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := run("status"); err == nil {
		t.Fatal("status reported a stopped daemon as running")
	}
	if err := run("start"); err != nil {
		t.Fatalf("restart after stop: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := run("stop"); err != nil {
		t.Fatalf("stop after restart: %v", err)
	}
	log, err := os.ReadFile(filepath.Join(directory, "client.log"))
	if err != nil || strings.Count(string(log), "started\n") != 2 {
		t.Fatalf("expected two daemon starts in the retained log, log = %q, %v", log, err)
	}
}
