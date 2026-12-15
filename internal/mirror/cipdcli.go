package mirror

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/iMu3ic/cipd-meta-service/internal/index"
)

// Runner runs an external command and returns its standard output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return execRunnerWithEnv(ctx, nil, name, args...)
}

func execRunnerWithEnv(ctx context.Context, extraEnv []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(extraEnv) != 0 {
		cmd.Env = mergeEnv(os.Environ(), extraEnv)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func mergeEnv(base, extra []string) []string {
	values := make(map[string]string, len(base)+len(extra))
	order := make([]string, 0, len(base)+len(extra))
	for _, entry := range append(base, extra...) {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, exists := values[key]; !exists {
			order = append(order, key)
		}
		values[key] = value
	}
	out := make([]string, 0, len(values))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out
}

// CLI is an Upstream that drives the real cipd client.
type CLI struct {
	// Binary is the path to the cipd client; "cipd" if empty.
	Binary string
	// ServiceURL is the upstream CIPD backend; the client's default if empty.
	ServiceURL string
	// ProxyURL, when set, is applied only to the cipd subprocess.
	ProxyURL string
	// Run runs commands; a real exec if nil. Tests replace it.
	Run Runner
}

func (c *CLI) run(ctx context.Context, args ...string) ([]byte, error) {
	bin := c.Binary
	if bin == "" {
		bin = "cipd"
	}
	if c.ServiceURL != "" {
		args = append(args, "-service-url", c.ServiceURL)
	}
	if c.Run != nil {
		return c.Run(ctx, bin, args...)
	}
	if c.ProxyURL == "" {
		return execRunner(ctx, bin, args...)
	}
	if _, err := url.ParseRequestURI(c.ProxyURL); err != nil {
		return nil, fmt.Errorf("invalid upstream proxy URL %q: %w", c.ProxyURL, err)
	}
	return execRunnerWithEnv(ctx, []string{"HTTP_PROXY=" + c.ProxyURL, "HTTPS_PROXY=" + c.ProxyURL}, bin, args...)
}

// Resolve runs "cipd resolve <pkg> -version <version>".
func (c *CLI) Resolve(ctx context.Context, pkg, version string) (string, error) {
	out, err := c.run(ctx, "resolve", pkg, "-version", version)
	if err != nil {
		return "", err
	}
	return parseResolve(out)
}

// Fetch runs "cipd pkg-fetch <pkg> -version <instance ID> -out <dst>". The
// instance ID, not the original version, is used so that the file is exactly
// the instance that Resolve returned.
func (c *CLI) Fetch(ctx context.Context, pkg, instanceID, dst string) error {
	_, err := c.run(ctx, "pkg-fetch", pkg, "-version", instanceID, "-out", dst)
	return err
}

// parseResolve extracts the instance ID from the last line of the output of
// "cipd resolve", which looks like "<package>:<instance ID>".
func parseResolve(out []byte) (string, error) {
	text := strings.TrimSpace(string(out))
	if text == "" {
		return "", fmt.Errorf("cipd resolve printed nothing")
	}
	lines := strings.Split(text, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	i := strings.LastIndex(last, ":")
	if i < 0 {
		return "", fmt.Errorf("cannot parse cipd resolve output %q", last)
	}
	id := last[i+1:]
	if _, ok := index.HexFromInstanceID(id); !ok {
		return "", fmt.Errorf("cipd resolve returned %q, which is not a SHA-256 instance ID", id)
	}
	return id, nil
}
