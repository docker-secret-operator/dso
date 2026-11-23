//go:build linux

package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

// openPTY opens a real pseudo-terminal pair. REAL TERMINAL TEST: the kernel's line discipline,
// not a fake, decides whether typed characters are echoed.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no /dev/ptmx: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = m.Close()
		t.Skipf("cannot unlock the pty: %v", err)
	}
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = m.Close()
		t.Skipf("cannot get the pty number: %v", err)
	}
	sl, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = m.Close()
		t.Skipf("cannot open the pty slave: %v", err)
	}
	t.Cleanup(func() { _ = sl.Close(); _ = m.Close() })
	return m, sl
}

// watch collects everything that appears on the terminal's display side (the master end).
type ptyDisplay struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func watchDisplay(m *os.File) *ptyDisplay {
	w := &ptyDisplay{}
	go func() {
		b := make([]byte, 512)
		for {
			n, err := m.Read(b)
			if n > 0 {
				w.mu.Lock()
				w.buf.Write(b[:n])
				w.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	return w
}

func (w *ptyDisplay) String() string { w.mu.Lock(); defer w.mu.Unlock(); return w.buf.String() }

const typed = "pty-typed-secret-7781"

func TestM4_RealTerminal_HiddenReadDoesNotEcho(t *testing.T) {
	m, sl := openPTY(t)
	w := watchDisplay(m)
	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte(typed + "\n"))
	}()
	got, err := readHiddenPassword(int(sl.Fd()), sl, "Password: ")
	if err != nil || string(got) != typed {
		t.Fatalf("read %q err %v", got, err)
	}
	time.Sleep(200 * time.Millisecond) // let the display side drain
	shown := w.String()
	if !strings.Contains(shown, "Password: ") {
		t.Fatalf("the prompt should be visible on the terminal: %q", shown)
	}
	if strings.Contains(shown, typed) {
		t.Fatalf("the typed password was ECHOED to the terminal display: %q", shown)
	}
}

// Control: with the terminal's default (echo on) a plain line read DOES show what was typed.
// This proves the test above could detect echo, i.e. that it is not vacuous.
func TestM4_RealTerminal_ControlPlainReadEchoes(t *testing.T) {
	m, sl := openPTY(t)
	w := watchDisplay(m)
	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte(typed + "\n"))
	}()
	line, err := bufio.NewReader(sl).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != typed {
		t.Fatalf("read %q err %v", line, err)
	}
	time.Sleep(200 * time.Millisecond)
	if !strings.Contains(w.String(), typed) {
		t.Fatalf("control failed: an echoing read should have shown the text on the display, saw %q", w.String())
	}
}

// The command's terminal path end to end on a real pty: two hidden reads, a match, no echo.
func TestM4_RealTerminal_TwiceAndMismatch(t *testing.T) {
	m, sl := openPTY(t)
	w := watchDisplay(m)
	env := uiMutateEnv{readSecret: func(p string) ([]byte, error) { return readHiddenPassword(int(sl.Fd()), sl, p) }}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte(typed + "\n"))
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte(typed + "\n"))
	}()
	got, err := readTerminalPasswordTwice(env)
	if err != nil || string(got) != typed {
		t.Fatalf("matching entry: %q %v", got, err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte("first-one-123456\n"))
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte("second-one-12345\n"))
	}()
	if got, err := readTerminalPasswordTwice(env); err == nil || got != nil {
		t.Fatalf("a mismatch must be refused: %q %v", got, err)
	}
	time.Sleep(200 * time.Millisecond)
	for _, secret := range []string{typed, "first-one-123456", "second-one-12345"} {
		if strings.Contains(w.String(), secret) {
			t.Fatalf("%q was echoed: %q", secret, w.String())
		}
	}
}

// ---- the PRODUCTION password path (defaultUIMutateEnv), not a test-only closure -------------

// productionEnv builds the real environment the command uses, with the process's standard
// streams pointed at the given stdin. stdout is a pipe so it is deliberately NOT a terminal:
// a production closure bound to the wrong descriptor therefore cannot read the pty.
func productionEnv(t *testing.T, stdin *os.File) uiMutateEnv {
	t.Helper()
	oldIn, oldOut := os.Stdin, os.Stdout
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin, os.Stdout = stdin, pw
	t.Cleanup(func() { os.Stdin, os.Stdout = oldIn, oldOut; _ = pr.Close(); _ = pw.Close() })
	return defaultUIMutateEnv(&cobra.Command{}, "")
}

func TestM4_Production_ReadSecretUsesStdinTerminalWithoutEcho(t *testing.T) {
	m, sl := openPTY(t)
	w := watchDisplay(m)
	env := productionEnv(t, sl)
	if !env.stdinTTY() {
		t.Fatal("the production stdinTTY must see the pty bound to stdin as a terminal")
	}
	if env.stdoutTTY() {
		t.Fatal("stdout is a pipe here and must not be reported as a terminal")
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte(typed + "\n"))
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte(typed + "\n"))
	}()
	got, err := readTerminalPasswordTwice(env) // production readSecret, called as ui enable calls it
	if err != nil || string(got) != typed {
		t.Fatalf("production path read %q err %v", got, err)
	}
	time.Sleep(200 * time.Millisecond)
	if strings.Contains(w.String(), typed) {
		t.Fatalf("the production path ECHOED the password: %q", w.String())
	}
}

func TestM4_Production_MismatchIsRefusedWithoutLeaking(t *testing.T) {
	m, sl := openPTY(t)
	w := watchDisplay(m)
	env := productionEnv(t, sl)
	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte("first-one-123456\n"))
		time.Sleep(150 * time.Millisecond)
		_, _ = m.Write([]byte("second-one-12345\n"))
	}()
	got, err := readTerminalPasswordTwice(env)
	if err == nil || got != nil {
		t.Fatalf("a mismatch must be refused: %q %v", got, err)
	}
	time.Sleep(200 * time.Millisecond)
	for _, secret := range []string{"first-one-123456", "second-one-12345"} {
		if strings.Contains(w.String(), secret) || strings.Contains(err.Error(), secret) {
			t.Fatalf("%q leaked (display %q, error %v)", secret, w.String(), err)
		}
	}
}

func TestM4_Production_PipedStdinIsNotATerminal(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pw.Close() }()
	env := productionEnv(t, pr)
	if env.stdinTTY() {
		t.Fatal("a pipe on stdin must keep using the piped (non-terminal) password path")
	}
	// and a hidden read on a non-terminal fails cleanly, without echoing or leaking
	if _, err := env.readSecret("x: "); err == nil || strings.Contains(err.Error(), "password:") {
		t.Fatalf("expected a clean error, got %v", err)
	}
}
