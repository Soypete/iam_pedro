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
		{name: "pin has a second line", pin: "1.2.3\n6.6.6\n", wantErr: "exact x.y.z"},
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
	out, err := exec.Command("sh", "require-pinned-kei-proxy.sh", "", "kei-proxy.version").CombinedOutput()
	if err != nil {
		t.Fatalf("kei-proxy.version is refused: %v\n%s", err, out)
	}
	checksums := readFile(t, "kei-proxy.sha256")
	for _, arch := range []string{"x86_64", "arm64"} {
		archive := fmt.Sprintf("kei-proxy_%s_Linux_%s.tar.gz", strings.TrimSpace(string(out)), arch)
		if !strings.Contains(checksums, "  "+archive+"\n") {
			t.Errorf("kei-proxy.sha256 has no checksum for %s", archive)
		}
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
		{name: "no checksum for this archive", version: "1.2.3", arch: "arm64", checksums: sum + "  " + amd64Archive + "\n", wantCode: 1, wantErr: "no checksum for"},
		{name: "empty version", arch: "amd64", wantCode: 2, wantErr: "invalid kei-proxy version"},
		{name: "version with a path", version: "../1.2.3", arch: "amd64", wantCode: 2, wantErr: "invalid kei-proxy version"},
		{name: "unsupported architecture", version: "1.2.3", arch: "riscv64", wantCode: 2, wantErr: "unsupported architecture"},
		{name: "release not found", version: "9.9.9", arch: "amd64", checksums: sum + "  kei-proxy_9.9.9_Linux_x86_64.tar.gz\n", wantCode: 22},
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
			checksums := filepath.Join(dir, "checksums")
			writeFile(t, checksums, tt.checksums, 0o600)
			// Takes -o FILE and, last, the URL; 22 is curl's exit code for a 404.
			writeFile(t, filepath.Join(bin, "curl"), `#!/bin/sh
case "$*" in "--proto =https "*) ;; *) echo "HTTPS is not enforced" >&2; exit 1 ;; esac
while [ "$#" -gt 1 ]; do [ "$1" != -o ] || out="$2"; shift; done
[ -f "$RELEASE_DIR/${1##*/}" ] || exit 22
cp "$RELEASE_DIR/${1##*/}" "$out"
`, 0o755)

			cmd := exec.Command("sh", "install-kei-proxy.sh", tt.version, checksums, dest)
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
  runtime)
    : >"$HOME/bootstrapping"
    [ -z "${KEI_FAKE_BOOTSTRAP_HANGS:-}" ] || exec sleep 60
    exit "${KEI_FAKE_BOOTSTRAP_EXIT:-0}" ;;
  status)
    [ -z "${KEI_FAKE_PROBE_HANGS:-}" ] || exec sleep 60
    [ -f "$HOME/ready" ] ;;
  serve)
    [ -z "${KEI_FAKE_SERVE_EXIT:-}" ] || exit "$KEI_FAKE_SERVE_EXIT"
    trap 'echo "proxy stopped" >>"$HOME/events"; exit 0' TERM
    [ -n "${KEI_FAKE_NEVER_READY:-}" ] || : >"$HOME/ready"
    : >"$HOME/serving"
    while [ ! -f "$HOME/kill-proxy" ]; do sleep 0.1; done
    exit "$(cat "$HOME/kill-proxy")" ;;
esac
`

// fakeBot records its arguments and environment, then runs until it is told to
// stop.
const fakeBot = `#!/bin/sh
env >"$HOME/bot.env"
trap 'echo "bot stopped" >>"$HOME/events"; exit 0' TERM
[ -z "${BOT_IGNORES_TERM:-}" ] || trap '' TERM
echo "$*" >"$HOME/bot.args"
[ -z "${BOT_EXIT:-}" ] || exit "$BOT_EXIT"
while :; do sleep 0.1; done
`

const proxyStopped = "proxy stopped\n"

// container runs entrypoint.sh with stand-ins for kei-proxy and /app/twitch.
type container struct {
	home   string
	cmd    *exec.Cmd
	output bytes.Buffer
}

func newContainer(t *testing.T, args []string, env ...string) *container {
	t.Helper()
	c := &container{home: t.TempDir()}
	bot, script := filepath.Join(c.home, "bot"), filepath.Join(c.home, "entrypoint.sh")
	writeFile(t, filepath.Join(c.home, "kei-proxy"), fakeKeiProxy, 0o755)
	writeFile(t, bot, fakeBot, 0o755)
	source := readFile(t, "entrypoint.sh")
	const defaultCmd = "\ndefault_cmd=/app/twitch\n"
	if strings.Count(source, defaultCmd) != 1 {
		t.Fatal("entrypoint.sh does not set default_cmd=/app/twitch once")
	}
	writeFile(t, script, strings.Replace(source, defaultCmd, "\ndefault_cmd="+bot+"\n", 1), 0o755)
	c.cmd = exec.Command("sh", append([]string{script}, args...)...)
	c.cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + c.home,
		"KEI_PROXY_BIN=" + filepath.Join(c.home, "kei-proxy"),
		"KEI_RUNTIME_STATE_DIR=" + filepath.Join(c.home, "data", "state"),
		"KEI_RUNTIME_SOCKET_PATH=" + filepath.Join(c.home, "runtime.sock"),
		"KEI_RUNTIME_TOKEN=" + fakeToken,
		"KEI_RUNTIME_CONTROL_PLANE_URL=https://kei.example",
		"TWITCH_SECRET=twitch-secret-value",
		"POSTGRES_URL=postgres-secret-value",
		"odd.name-*=odd-secret-value",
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
	timer := time.AfterFunc(30*time.Second, func() { _ = c.cmd.Process.Kill() })
	err := c.cmd.Wait()
	if !timer.Stop() {
		t.Fatalf("entrypoint did not exit; output:\n%s", c.output.String())
	}
	if strings.Contains(c.output.String(), fakeToken) {
		t.Error("the runtime token was printed")
	}
	return exitCode(t, err)
}

// read returns a file the stand-ins wrote, or "" if it does not exist.
func (c *container) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.home, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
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
		name, env, wantErr, wantEvents string
	}{
		{name: "no token", env: "KEI_RUNTIME_TOKEN=", wantErr: "KEI_RUNTIME_TOKEN is not set"},
		{name: "token file is missing", env: "KEI_RUNTIME_TOKEN_FILE=/nonexistent", wantErr: "cannot read KEI_RUNTIME_TOKEN_FILE (/nonexistent)"},
		{name: "token file is empty", env: "KEI_RUNTIME_TOKEN_FILE=/dev/null", wantErr: "KEI_RUNTIME_TOKEN is not set"},
		{name: "no control plane URL", env: "KEI_RUNTIME_CONTROL_PLANE_URL=", wantErr: "KEI_RUNTIME_CONTROL_PLANE_URL is not set"},
		{name: "bootstrap fails", env: "KEI_FAKE_BOOTSTRAP_EXIT=1", wantErr: "runtime bootstrap failed"},
		{name: "bootstrap hangs", env: "KEI_FAKE_BOOTSTRAP_HANGS=1", wantErr: "bootstrap did not finish in 2s"},
		{name: "serve exits before it is ready", env: "KEI_FAKE_SERVE_EXIT=0", wantErr: "exited before it was ready"},
		{name: "serve is never ready", env: "KEI_FAKE_NEVER_READY=1", wantErr: "not ready 2s after", wantEvents: proxyStopped},
		{name: "the probe hangs", env: "KEI_FAKE_PROBE_HANGS=1", wantErr: "not ready 2s after", wantEvents: proxyStopped},
		{name: "state directory cannot be created", env: "KEI_RUNTIME_STATE_DIR=/dev/null/state", wantErr: "/dev/null/state is not a directory owned by"},
		{name: "state directory has another owner", env: "KEI_RUNTIME_STATE_DIR=/", wantErr: "/ is not a directory owned by"},
		{name: "socket directory is missing", env: "KEI_RUNTIME_SOCKET_PATH=/nonexistent/s.sock", wantErr: "/nonexistent is not a directory"},
		{name: "ready timeout is not a number", env: "KEI_PROXY_READY_TIMEOUT=1m", wantErr: "whole number"},
		{name: "listener is not on loopback", env: "KEI_PROXY_LISTEN_ADDR=0.0.0.0:8085", wantErr: "must be a loopback address"},
		{name: "listener has no port", env: "KEI_PROXY_LISTEN_ADDR=localhost:", wantErr: "must end in a port number"},
		{name: "listener port is not a number", env: "KEI_PROXY_LISTEN_ADDR=127.0.0.1:http", wantErr: "must end in a port number"},
		{name: "listener is an address only", env: "KEI_PROXY_LISTEN_ADDR=127.0.0.1", wantErr: "must end in a port number"},
		{name: "listener is on every interface", env: "KEI_PROXY_LISTEN_ADDR=:8085", wantErr: "must be a loopback address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env == "KEI_RUNTIME_STATE_DIR=/" && os.Getuid() == 0 {
				t.Skip("root owns /")
			}
			t.Parallel()
			c := newContainer(t, nil, "KEI_PROXY_READY_TIMEOUT=2", tt.env)
			c.start(t)
			code := c.wait(t)
			out := c.output.String()
			if code != 1 || !strings.Contains(out, tt.wantErr) || !strings.Contains(out, "not starting the bot") {
				t.Errorf("exit %d, output %q; want exit 1 containing %q", code, out, tt.wantErr)
			}
			if c.read(t, "bot.env") != "" {
				t.Error("the bot was started")
			}
			if got := c.read(t, "events"); got != tt.wantEvents {
				t.Errorf("events = %q, want %q", got, tt.wantEvents)
			}
		})
	}
}

func TestEntrypointArguments(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantArgs string
	}{
		{name: "none", wantArgs: "\n"},
		{name: "flags only", args: []string{"-errorLevel", "debug"}, wantArgs: "-errorLevel debug\n"},
		{name: "a command", args: []string{"sh", "-c", `echo "$1" >"$HOME/bot.args"`, "sh", "two words"}, wantArgs: "two words\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newContainer(t, tt.args, "BOT_EXIT=0")
			c.start(t)
			if code := c.wait(t); code != 0 {
				t.Errorf("exit %d, want 0; output:\n%s", code, c.output.String())
			}
			if got := c.read(t, "bot.args"); got != tt.wantArgs {
				t.Errorf("bot args = %q, want %q", got, tt.wantArgs)
			}
		})
	}
}

func TestEntrypointSeparatesEnvironments(t *testing.T) {
	t.Parallel()
	c := newContainer(t, nil, "BOT_EXIT=7")
	c.start(t)
	if code := c.wait(t); code != 7 {
		t.Errorf("exit %d, want the bot's 7; output:\n%s", code, c.output.String())
	}
	if got := c.read(t, "events"); got != proxyStopped {
		t.Errorf("events = %q, want kei-proxy stopped after the bot exited", got)
	}

	calls := c.read(t, "proxy.calls")
	if !strings.HasPrefix(calls, "runtime bootstrap\n") || !strings.Contains(calls, "serve\n") {
		t.Errorf("kei-proxy calls = %q, want bootstrap first and then serve", calls)
	}
	if strings.Contains(calls, fakeToken) {
		t.Error("the runtime token is on kei-proxy's command line")
	}
	proxyEnv := c.read(t, "proxy.env")
	for _, secret := range []string{"TWITCH_SECRET", "twitch-secret-value", "POSTGRES_URL", "postgres-secret-value", "odd-secret-value", "BOT_EXIT"} {
		if strings.Contains(proxyEnv, secret) {
			t.Errorf("kei-proxy's environment has %s", secret)
		}
	}
	for _, want := range []string{"KEI_RUNTIME_TOKEN=" + fakeToken + "\n", "KEI_PROXY_LISTEN_ADDR=127.0.0.1:8085\n"} {
		if !strings.Contains(proxyEnv, want) {
			t.Errorf("kei-proxy's environment lacks %s", strings.SplitN(want, "=", 2)[0])
		}
	}

	botEnv := c.read(t, "bot.env")
	for _, want := range []string{"TWITCH_SECRET=twitch-secret-value\n", "KEI_RUNTIME_TOKEN=" + fakeToken + "\n", "KEI_RUNTIME_SOCKET_PATH="} {
		if !strings.Contains(botEnv, want) {
			t.Errorf("the bot's environment lacks %s", strings.SplitN(want, "=", 2)[0])
		}
	}
}

func TestEntrypointReadsTheTokenFile(t *testing.T) {
	t.Parallel()
	tokenFile := filepath.Join(t.TempDir(), "kei")
	writeFile(t, tokenFile, fakeToken+"\n", 0o600)
	c := newContainer(t, nil, "BOT_EXIT=0", "KEI_RUNTIME_TOKEN=", "KEI_RUNTIME_TOKEN_FILE="+tokenFile)
	c.start(t)
	if code := c.wait(t); code != 0 {
		t.Errorf("exit %d, want 0; output:\n%s", code, c.output.String())
	}
	for _, name := range []string{"proxy.env", "bot.env"} {
		if !strings.Contains(c.read(t, name), "KEI_RUNTIME_TOKEN="+fakeToken+"\n") {
			t.Errorf("%s has no runtime token", name)
		}
	}
	if strings.Contains(c.read(t, "proxy.calls"), fakeToken) {
		t.Error("the runtime token is on kei-proxy's command line")
	}
}

func TestEntrypointExitsWhenKeiProxyDies(t *testing.T) {
	for status, want := range map[string]int{"0": 1, "9": 9} {
		t.Run("status "+status, func(t *testing.T) {
			t.Parallel()
			c := newContainer(t, nil)
			c.start(t)
			c.waitForFile(t, "bot.args")
			// Renamed into place, so the stand-in never reads a partial file.
			tmp := filepath.Join(c.home, "kill-proxy.tmp")
			writeFile(t, tmp, status, 0o600)
			if err := os.Rename(tmp, filepath.Join(c.home, "kill-proxy")); err != nil {
				t.Fatal(err)
			}
			if code := c.wait(t); code != want {
				t.Errorf("exit %d, want %d; output:\n%s", code, want, c.output.String())
			}
			if got := c.read(t, "events"); got != "bot stopped\n" {
				t.Errorf("events = %q, want the bot stopped", got)
			}
		})
	}
}

func TestEntrypointStopsOnSignal(t *testing.T) {
	tests := []struct {
		name       string
		env        string
		signal     syscall.Signal
		after      string // the file that shows the script has got this far
		wantCode   int
		wantEvents string
		wantOutput string
	}{
		{name: "SIGTERM while the bot runs", signal: syscall.SIGTERM, after: "bot.args", wantCode: 143, wantEvents: "bot stopped\nproxy stopped\n"},
		{name: "SIGINT while the bot runs", signal: syscall.SIGINT, after: "bot.args", wantCode: 130, wantEvents: "bot stopped\nproxy stopped\n"},
		{name: "SIGTERM during bootstrap", env: "KEI_FAKE_BOOTSTRAP_HANGS=1", signal: syscall.SIGTERM, after: "bootstrapping", wantCode: 143},
		{name: "SIGTERM before kei-proxy is ready", env: "KEI_FAKE_NEVER_READY=1", signal: syscall.SIGTERM, after: "serving", wantCode: 143, wantEvents: proxyStopped},
		{name: "the bot ignores SIGTERM", env: "BOT_IGNORES_TERM=1", signal: syscall.SIGTERM, after: "bot.args", wantCode: 143, wantEvents: proxyStopped, wantOutput: "did not stop in 10s; killing it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newContainer(t, nil, tt.env)
			c.start(t)
			c.waitForFile(t, tt.after)
			if err := c.cmd.Process.Signal(tt.signal); err != nil {
				t.Fatal(err)
			}
			if code := c.wait(t); code != tt.wantCode {
				t.Errorf("exit %d, want %d; output:\n%s", code, tt.wantCode, c.output.String())
			}
			if got := c.read(t, "events"); got != tt.wantEvents {
				t.Errorf("events = %q, want %q", got, tt.wantEvents)
			}
			if !strings.Contains(c.output.String(), tt.wantOutput) {
				t.Errorf("output %q does not contain %q", c.output.String(), tt.wantOutput)
			}
		})
	}
}
