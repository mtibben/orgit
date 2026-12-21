package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	netrc "github.com/jdx/go-netrc"
)

// Resolve once when constructing the sync's API client. Git continues to
// manage its own credentials for clones and fetches.
func apiToken(ctx context.Context, host string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	machine := host
	if host == "github.com" {
		machine = "api.github.com"
		if token := firstToken("GH_TOKEN", "GITHUB_TOKEN"); token != "" {
			return token, nil
		}
	} else if gitlabTokenAppliesTo(host) {
		if token := firstToken("GITLAB_TOKEN", "GLAB_TOKEN", "GITLAB_ACCESS_TOKEN"); token != "" {
			return token, nil
		}
	}
	if token := getNetrcPasswordForMachine(machine); token != "" {
		return token, nil
	}
	return cliToken(ctx, host)
}

// Every configured glab host alias must agree with the requested HTTPS
// endpoint. Only an entirely unset target defaults to gitlab.com.
func gitlabTokenAppliesTo(host string) bool {
	host = strings.TrimSuffix(host, ":443")
	configured := false
	for _, key := range []string{"GITLAB_HOST", "GITLAB_URI", "GL_HOST"} {
		raw := os.Getenv(key)
		if raw == "" {
			continue
		}
		configured = true
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
		if !strings.EqualFold(strings.TrimSuffix(u.Host, ":443"), host) {
			return false
		}
	}
	return configured || strings.EqualFold(host, "gitlab.com")
}

func getNetrcPasswordForMachine(machine string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	n, err := netrc.Parse(filepath.Join(home, ".netrc"))
	if err != nil {
		return ""
	}
	if m := n.Machine(machine); m != nil {
		return m.Get("password")
	}
	return ""
}

func firstToken(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

func cliToken(ctx context.Context, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if host == "github.com" {
		cmd = exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", host)
		cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
	} else {
		// Ask glab's Git credential helper for this host, including credentials
		// stored in the keyring. Never inherit a token for another server.
		cmd = exec.CommandContext(ctx, "glab", "auth", "git-credential", "get")
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		cmd.Env = append(os.Environ(), "GITLAB_HOST="+host, "GITLAB_URI=", "GL_HOST=",
			"GITLAB_TOKEN=", "GLAB_TOKEN=",
			"GITLAB_ACCESS_TOKEN=", "OAUTH_TOKEN=", "CI_JOB_TOKEN=", "GLAB_CHECK_UPDATE=false")
	}
	cmd.WaitDelay = time.Second
	cmd.Stderr = io.Discard // helper diagnostics can contain credentials
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("looking up credentials for %s: %w", host, ctx.Err())
	}
	if errors.Is(err, exec.ErrNotFound) || (cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1) {
		return "", nil // CLI absent or no saved login
	}
	if err != nil {
		return "", fmt.Errorf("could not read %s credentials for %s", cmd.Args[0], host)
	}
	if host == "github.com" {
		return strings.TrimSpace(string(out)), nil
	}
	for _, line := range strings.Split(string(out), "\n") {
		if password, ok := strings.CutPrefix(line, "password="); ok {
			return strings.TrimSpace(password), nil
		}
	}
	return "", nil
}

func apiHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: apiTransport{transport}, CheckRedirect: checkAPIRedirect}
}

type apiTransport struct{ http.RoundTripper }

func (t apiTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && isRedirectStatus(resp.StatusCode) {
		// net/http parses Location before CheckRedirect and quotes the full
		// value on parse errors. Leave invalid redirects for apiError instead.
		if loc := resp.Header.Get("Location"); loc != "" {
			if _, err := req.URL.Parse(loc); err != nil {
				resp.Header.Del("Location")
			}
		}
	}
	return resp, err
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// Follow repository moves within the API, but never forward authentication
// to a different server or a plaintext endpoint.
func checkAPIRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host || len(via) >= 10 {
		// net/http includes the Location URL in ordinary redirect errors.
		// Return the response so neither SDK logs a signed URL.
		return http.ErrUseLastResponse
	}
	return nil
}
