package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Config holds the credentials and target environment for the Aspire API.
type Config struct {
	ClientID     string
	ClientSecret string
	Env          string
}

var baseURLs = map[string]string{
	"prod":    "https://api.aspireapp.com/public/v1",
	"sandbox": "https://demo-api.demo.aspireapp.com/public/v1",
}

// envFileCandidates lists dotenv files in precedence order. The first file to
// define a key wins; real environment variables always beat all of them.
func envFileCandidates() []string {
	var out []string
	if p := os.Getenv("ASPIRE_ENV_FILE"); p != "" {
		out = append(out, p)
	}
	out = append(out, ".aspire.env")
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out,
			filepath.Join(home, ".config", "aspire", "config.env"),
			filepath.Join(home, ".aspire.env"),
		)
	}
	return out
}

// allowedDotenvKeys restricts what a dotenv file may define.
//
// This is a security boundary, not tidiness. ./.aspire.env is read from the
// current working directory, so simply cd-ing into an untrusted repository must
// not let a checked-in file set arbitrary environment variables. Without this
// allowlist, a planted file could set HTTPS_PROXY to route traffic through an
// attacker and SSL_CERT_FILE to make Go trust their CA — a complete MITM of the
// login call, leaking both the client secret and the bearer token.
var allowedDotenvKeys = map[string]bool{
	"ASPIRE_CLIENT_ID":     true,
	"ASPIRE_CLIENT_SECRET": true,
	"ASPIRE_ENV":           true,
}

// loadDotenv reads KEY=VALUE lines for the allowlisted keys only, skipping any
// key already set in the environment so that explicit env vars and earlier
// files take precedence.
func loadDotenv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	warnIfWorldReadable(f, path)

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if !allowedDotenvKeys[k] {
			continue
		}
		// Strip trailing comments only for unquoted values.
		v = strings.TrimSpace(v)
		if !strings.HasPrefix(v, `"`) && !strings.HasPrefix(v, "'") {
			if i := strings.Index(v, " #"); i >= 0 {
				v = strings.TrimSpace(v[:i])
			}
		}
		v = strings.Trim(v, `"'`)
		if _, exists := os.LookupEnv(k); !exists {
			os.Setenv(k, v)
		}
	}
}

// warnIfWorldReadable nudges the user when a credentials file is readable by
// anyone but them, the way ssh complains about loose key permissions.
func warnIfWorldReadable(f *os.File, path string) {
	info, err := f.Stat()
	if err != nil {
		return
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		fmt.Fprintf(os.Stderr,
			"aspire: warning: %s is mode %04o; credentials should be 0600 (chmod 600 %q)\n",
			path, mode, path)
	}
}

func loadConfig(envOverride string) (Config, error) {
	for _, p := range envFileCandidates() {
		loadDotenv(p)
	}

	c := Config{
		ClientID:     strings.TrimSpace(os.Getenv("ASPIRE_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("ASPIRE_CLIENT_SECRET")),
		Env:          strings.ToLower(strings.TrimSpace(os.Getenv("ASPIRE_ENV"))),
	}
	if envOverride != "" {
		c.Env = strings.ToLower(strings.TrimSpace(envOverride))
	}
	if c.Env == "" {
		c.Env = "prod"
	}
	if _, ok := baseURLs[c.Env]; !ok {
		return c, fmt.Errorf("unknown environment %q (want prod or sandbox)", c.Env)
	}
	if c.ClientID == "" || c.ClientSecret == "" {
		return c, fmt.Errorf(
			"missing credentials: set ASPIRE_CLIENT_ID and ASPIRE_CLIENT_SECRET,\n"+
				"or create one of:\n  %s",
			strings.Join(envFileCandidates(), "\n  "))
	}
	return c, nil
}
