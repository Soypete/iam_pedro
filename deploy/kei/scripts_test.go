// Package kei_test tests the scripts that put kei-proxy in the Twitch image,
// with stand-ins for curl, kei-proxy and the bot.
package kei_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const fakeToken = "kh_live_test_token_value"

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("run script: %v", err)
	}
	return exitErr.ExitCode()
}

func TestRequirePinnedKeiProxy(t *testing.T) {
	tests := []struct {
		name, requested, pin string
		wantOut              string
		wantErr              string
	}{
		{name: "no request uses the pin", pin: "1.2.3\n", wantOut: "1.2.3\n"},
		{name: "request equal to the pin", requested: "1.2.3", pin: "1.2.3\n", wantOut: "1.2.3\n"},
		{name: "request other than the pin", requested: "1.2.4", pin: "1.2.3\n", wantErr: "pins 1.2.3"},
		{name: "pin is not a version", pin: "latest\n", wantErr: "exact x.y.z"},
		{name: "pin is a prerelease", pin: "1.2.3-rc1\n", wantErr: "exact x.y.z"},
		{name: "pin is empty", pin: "", wantErr: "exact x.y.z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pinFile := filepath.Join(t.TempDir(), "version")
			writeFile(t, pinFile, tt.pin, 0o600)
			var stdout, stderr bytes.Buffer
			cmd := exec.Command("sh", "require-pinned-kei-proxy.sh", tt.requested, pinFile)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			code := exitCode(t, cmd.Run())
			if (code != 0) != (tt.wantErr != "") || !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("exit %d, stderr %q; want error containing %q", code, stderr.String(), tt.wantErr)
			}
			if stdout.String() != tt.wantOut {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantOut)
			}
		})
	}
}

func TestCommittedPinIsValid(t *testing.T) {
	if out, err := exec.Command("sh", "require-pinned-kei-proxy.sh", "", "kei-proxy.version").CombinedOutput(); err != nil {
		t.Fatalf("kei-proxy.version is refused: %v\n%s", err, out)
	}
}

// releaseArchive is a kei-proxy release tarball holding content as the binary.
func releaseArchive(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "kei-proxy", Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInstallKeiProxy(t *testing.T) {
	const amd64Archive = "kei-proxy_1.2.3_Linux_x86_64.tar.gz"
	archive := releaseArchive(t, "the binary")
	sum := fmt.Sprintf("%x", sha256.Sum256(archive))
	tests := []struct {
		name, version, arch string
		checksums           string
		wantCode            int
		wantErr             string
	}{
		{name: "verified", version: "1.2.3", arch: "amd64", checksums: sum + "  " + amd64Archive + "\n"},
		{name: "checksum mismatch", version: "1.2.3", arch: "amd64", checksums: strings.Repeat("0", 64) + "  " + amd64Archive + "\n", wantCode: 1, wantErr: "checksum mismatch"},
		{name: "no checksum for this archive", version: "1.2.3", arch: "arm64", checksums: sum + "  " + amd64Archive + "\n", wantCode: 1, wantErr: "checksum entry not found"},
		{name: "empty version", arch: "amd64", wantCode: 2, wantErr: "invalid kei-proxy version"},
		{name: "version with a path", version: "../1.2.3", arch: "amd64", wantCode: 2, wantErr: "invalid kei-proxy version"},
		{name: "unsupported architecture", version: "1.2.3", arch: "riscv64", wantCode: 2, wantErr: "unsupported architecture"},
		{name: "release not found", version: "9.9.9", arch: "amd64", wantCode: 22},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, release, dest := filepath.Join(dir, "bin"), filepath.Join(dir, "release"), filepath.Join(dir, "dest")
			for _, d := range []string{bin, release, dest} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(release, amd64Archive), string(archive), 0o600)
			writeFile(t, filepath.Join(release, "kei-proxy_1.2.3_Linux_arm64.tar.gz"), string(archive), 0o600)
			writeFile(t, filepath.Join(release, "kei-proxy_1.2.3_checksums.txt"), tt.checksums, 0o600)
			// curl -fsSL --retry 3 URL -o FILE; 22 is curl's exit code for a 404.
			writeFile(t, filepath.Join(bin, "curl"), `#!/bin/sh
[ -f "$RELEASE_DIR/${4##*/}" ] || exit 22
cp "$RELEASE_DIR/${4##*/}" "$6"
`, 0o755)

			cmd := exec.Command("sh", "install-kei-proxy.sh", tt.version, dest)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "RELEASE_DIR="+release, "TARGETARCH="+tt.arch)
			out, err := cmd.CombinedOutput()
			if code := exitCode(t, err); code != tt.wantCode || !strings.Contains(string(out), tt.wantErr) {
				t.Fatalf("exit %d, output %q; want exit %d containing %q", code, out, tt.wantCode, tt.wantErr)
			}
			installed := filepath.Join(dest, "kei-proxy")
			if tt.wantCode != 0 {
				if _, err := os.Stat(installed); !os.IsNotExist(err) {
					t.Errorf("a binary was installed after a failure (stat: %v)", err)
				}
				return
			}
			if got := readFile(t, installed); got != "the binary" {
				t.Errorf("installed %q", got)
			}
		})
	}
}

// fakeKeiProxy records each command and its environment in $HOME, and
// behaves as the KEI_FAKE_* variables say.
const fakeKeiProxy = `#!/bin/sh
echo "$*" >>"$HOME/proxy.calls"
env >>"$HOME/proxy.env"
case "$1" in
  runtime) exit "${KEI_FAKE_BOOTSTRAP_EXIT:-0}" ;;
  status) [ -f "$HOME/ready" ] ;;
  serve)
    [ -z "${KEI_FAKE_SERVE_EXIT:-}" ] || exit "$KEI_FAKE_SERVE_EXIT"
    trap 'echo "proxy stopped" >>"$HOME/events"; exit 0' TERM
    [ -n "${KEI_FAKE_NEVER_READY:-}" ] || : >"$HOME/ready"
    while [ ! -f "$HOME/kill-proxy" ]; do sleep 0.1; done
    exit 0 ;;
esac
`

// fakeBot records its environment, then runs until it is told to stop.
const fakeBot = `#!/bin/sh
env >"$HOME/bot.env"
trap 'echo "bot stopped" >>"$HOME/events"; exit 0' TERM
echo "$*" >"$HOME/bot.args"
[ -z "${BOT_EXIT:-}" ] || exit "$BOT_EXIT"
while :; do sleep 0.1; done
`

type container struct {
	home   string
	cmd    *exec.Cmd
	output bytes.Buffer
}

func newContainer(t *testing.T, env ...string) *container {
	t.Helper()
	c := &container{home: t.TempDir()}
	writeFile(t, filepath.Join(c.home, "kei-proxy"), fakeKeiProxy, 0o755)
	writeFile(t, filepath.Join(c.home, "bot"), fakeBot, 0o755)
	c.cmd = exec.Command("sh", "entrypoint.sh", filepath.Join(c.home, "bot"), "-errorLevel", "debug")
	c.cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + c.home,
		"KEI_PROXY_PATH=" + filepath.Join(c.home, "kei-proxy"),
		"KEI_RUNTIME_STATE_DIR=" + filepath.Join(c.home, "data", "state"),
		"KEI_RUNTIME_SOCKET_PATH=" + filepath.Join(c.home, "runtime.sock"),
		"KEI_RUNTIME_TOKEN=" + fakeToken,
		"TWITCH_SECRET=twitch-secret-value",
		"POSTGRES_URL=postgres-secret-value",
	}, env...)
	c.cmd.Stdout, c.cmd.Stderr = &c.output, &c.output
	return c
}

func (c *container) start(t *testing.T) {
	t.Helper()
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
}

// wait returns the exit code, failing the test if the script does not end.
func (c *container) wait(t *testing.T) int {
	t.Helper()
	timer := time.AfterFunc(20*time.Second, func() { _ = c.cmd.Process.Kill() })
	err := c.cmd.Wait()
	if !timer.Stop() {
		t.Fatalf("entrypoint did not exit; output:\n%s", c.output.String())
	}
	return exitCode(t, err)
}

func (c *container) waitForFile(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(c.home, name)); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = c.cmd.Process.Kill()
	_ = c.cmd.Wait()
	t.Fatalf("%s was not written; output:\n%s", name, c.output.String())
}

func TestEntrypointDoesNotStartTheBot(t *testing.T) {
	tests := []struct {
		name, env, wantErr string
	}{
		{"bootstrap fails", "KEI_FAKE_BOOTSTRAP_EXIT=1", "runtime bootstrap failed"},
		{"serve exits before it is ready", "KEI_FAKE_SERVE_EXIT=0", "exited before it was ready"},
		{"serve is never ready", "KEI_FAKE_NEVER_READY=1", "not ready after 1s"},
		{"state directory cannot be created", "KEI_RUNTIME_STATE_DIR=/dev/null/state", "/dev/null/state is not a directory owned by"},
		{"state directory has another owner", "KEI_RUNTIME_STATE_DIR=/", "/ is not a directory owned by"},
		{"socket directory is missing", "KEI_RUNTIME_SOCKET_PATH=/nonexistent/s.sock", "/nonexistent is not a directory"},
		{"ready timeout is not a number", "KEI_PROXY_READY_TIMEOUT=1m", "whole number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env == "KEI_RUNTIME_STATE_DIR=/" && os.Getuid() == 0 {
				t.Skip("root owns /")
			}
			t.Parallel()
			c := newContainer(t, "KEI_PROXY_READY_TIMEOUT=1", tt.env)
			c.start(t)
			code := c.wait(t)
			out := c.output.String()
			if code != 1 || !strings.Contains(out, tt.wantErr) || !strings.Contains(out, "not starting the bot") {
				t.Errorf("exit %d, output %q; want exit 1 containing %q", code, out, tt.wantErr)
			}
			if _, err := os.Stat(filepath.Join(c.home, "bot.env")); !os.IsNotExist(err) {
				t.Errorf("the bot was started (stat: %v)", err)
			}
			if strings.Contains(out, fakeToken) {
				t.Error("the runtime token was printed")
			}
		})
	}
}

func TestEntrypointSeparatesEnvironments(t *testing.T) {
	t.Parallel()
	c := newContainer(t, "BOT_EXIT=7", "KEI_PROXY_LISTEN_ADDR=0.0.0.0:8085")
	c.start(t)
	if code := c.wait(t); code != 7 {
		t.Errorf("exit %d, want the bot's 7; output:\n%s", code, c.output.String())
	}

	if info, err := os.Stat(filepath.Join(c.home, "data", "state")); err != nil || !info.IsDir() {
		t.Errorf("the state directory was not created: %v", err)
	}
	calls := readFile(t, filepath.Join(c.home, "proxy.calls"))
	if !strings.HasPrefix(calls, "runtime bootstrap\n") || !strings.Contains(calls, "serve\n") {
		t.Errorf("kei-proxy calls = %q, want bootstrap first and then serve", calls)
	}
	proxyEnv := readFile(t, filepath.Join(c.home, "proxy.env"))
	for _, secret := range []string{"TWITCH_SECRET", "twitch-secret-value", "POSTGRES_URL", "postgres-secret-value", "BOT_EXIT", "0.0.0.0"} {
		if strings.Contains(proxyEnv, secret) {
			t.Errorf("kei-proxy's environment has %s", secret)
		}
	}
	if !strings.Contains(proxyEnv, "KEI_RUNTIME_TOKEN="+fakeToken+"\n") {
		t.Error("kei-proxy's environment has no runtime token")
	}

	botEnv := readFile(t, filepath.Join(c.home, "bot.env"))
	for _, want := range []string{"TWITCH_SECRET=twitch-secret-value\n", "KEI_RUNTIME_TOKEN=" + fakeToken + "\n", "KEI_RUNTIME_SOCKET_PATH="} {
		if !strings.Contains(botEnv, want) {
			t.Errorf("the bot's environment lacks %s", strings.SplitN(want, "=", 2)[0])
		}
	}
	if got := readFile(t, filepath.Join(c.home, "bot.args")); got != "-errorLevel debug\n" {
		t.Errorf("bot args = %q", got)
	}
	if strings.Contains(c.output.String(), fakeToken) {
		t.Error("the runtime token was printed")
	}
}

func TestEntrypointExitsWhenKeiProxyDies(t *testing.T) {
	t.Parallel()
	c := newContainer(t)
	c.start(t)
	c.waitForFile(t, "bot.args")
	writeFile(t, filepath.Join(c.home, "kill-proxy"), "", 0o600)
	if code := c.wait(t); code != 1 {
		t.Errorf("exit %d, want 1; output:\n%s", code, c.output.String())
	}
	if got := readFile(t, filepath.Join(c.home, "events")); got != "bot stopped\n" {
		t.Errorf("events = %q, want the bot stopped", got)
	}
}

func TestEntrypointStopsTheBotBeforeKeiProxy(t *testing.T) {
	t.Parallel()
	c := newContainer(t)
	c.start(t)
	c.waitForFile(t, "bot.args")
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := c.wait(t); code != 143 {
		t.Errorf("exit %d, want 143; output:\n%s", code, c.output.String())
	}
	if got := readFile(t, filepath.Join(c.home, "events")); got != "bot stopped\nproxy stopped\n" {
		t.Errorf("events = %q, want the bot stopped before kei-proxy", got)
	}
}
