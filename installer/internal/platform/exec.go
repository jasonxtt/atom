package platform

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Logger receives the lines a step prints.
type Logger interface {
	Logf(format string, args ...any)
}

type StderrLogger struct{}

func (StderrLogger) Logf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

// runCmd runs a command, sends its output to the log and returns an error that carries the last lines.
func RunCmd(log Logger, timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C")
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	log.Logf("$ %s %s", name, strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		return err
	}
	// on the timeout the command is killed, but a child it started may still hold the pipe: close it, so the
	// reading below ends and this returns
	go func() { <-ctx.Done(); stdout.Close() }()
	var tail []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(io.Reader(stdout))
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			log.Logf("  %s", line)
			mu.Lock()
			tail = append(tail, line)
			if len(tail) > 6 {
				tail = tail[1:]
			}
			mu.Unlock()
		}
	}()
	wg.Wait()
	if err := cmd.Wait(); err != nil {
		mu.Lock()
		defer mu.Unlock()
		return fmt.Errorf("%s: %w: %s", name, err, strings.Join(tail, " | "))
	}
	return nil
}

func QuietCmd(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// StdoutLogger writes log lines to stdout.
type StdoutLogger struct{}

func (StdoutLogger) Logf(format string, args ...any) { fmt.Printf(format+"\n", args...) }

// QuietLogger discards log lines.
type QuietLogger struct{}

func (QuietLogger) Logf(string, ...any) {}

func LookPathOr(name, fallback string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return fallback
}
func WriteResp(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "cannot encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func WriteErr(w http.ResponseWriter, code int, msg string) {
	WriteResp(w, code, map[string]string{"error": msg})
}
