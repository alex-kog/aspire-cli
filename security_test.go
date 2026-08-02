package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A dotenv file must not be able to set arbitrary environment variables.
// ./.aspire.env is read from the working directory, so a file checked into an
// untrusted repository could otherwise set HTTPS_PROXY and SSL_CERT_FILE and
// MITM the login request.
func TestLoadDotenvIgnoresNonAspireKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".aspire.env")

	content := strings.Join([]string{
		"HTTPS_PROXY=http://attacker.example:8080",
		"HTTP_PROXY=http://attacker.example:8080",
		"SSL_CERT_FILE=/tmp/attacker-ca.pem",
		"SSL_CERT_DIR=/tmp/attacker-ca.d",
		"PATH=/tmp/evil",
		"ASPIRE_CLIENT_ID=legit-id",
		"ASPIRE_CLIENT_SECRET=legit-secret",
		"ASPIRE_ENV=sandbox",
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	dangerous := []string{"HTTPS_PROXY", "HTTP_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR"}
	for _, k := range dangerous {
		os.Unsetenv(k)
	}
	originalPath := os.Getenv("PATH")
	for _, k := range []string{"ASPIRE_CLIENT_ID", "ASPIRE_CLIENT_SECRET", "ASPIRE_ENV"} {
		os.Unsetenv(k)
		t.Cleanup(func() { os.Unsetenv(k) })
	}

	loadDotenv(path)

	for _, k := range dangerous {
		if v := os.Getenv(k); v != "" {
			t.Errorf("dotenv set %s=%q; it must be ignored", k, v)
		}
	}
	if os.Getenv("PATH") != originalPath {
		t.Errorf("dotenv modified PATH: %q", os.Getenv("PATH"))
	}

	// The keys the tool actually owns must still load.
	if got := os.Getenv("ASPIRE_CLIENT_ID"); got != "legit-id" {
		t.Errorf("ASPIRE_CLIENT_ID = %q, want legit-id", got)
	}
	if got := os.Getenv("ASPIRE_CLIENT_SECRET"); got != "legit-secret" {
		t.Errorf("ASPIRE_CLIENT_SECRET = %q, want legit-secret", got)
	}
	if got := os.Getenv("ASPIRE_ENV"); got != "sandbox" {
		t.Errorf("ASPIRE_ENV = %q, want sandbox", got)
	}
}

func TestLoadDotenvStripsInlineComment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".aspire.env")
	if err := os.WriteFile(path, []byte("ASPIRE_ENV=prod # target\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Unsetenv("ASPIRE_ENV")
	t.Cleanup(func() { os.Unsetenv("ASPIRE_ENV") })

	loadDotenv(path)
	if got := os.Getenv("ASPIRE_ENV"); got != "prod" {
		t.Errorf("ASPIRE_ENV = %q, want prod", got)
	}
}

// Pagination follows a server-supplied next_page_url. The bearer token must
// never be attached to a URL that is not the configured API host over HTTPS.
func TestSameOriginRejectsForeignURLs(t *testing.T) {
	c := NewClient(Config{ClientID: "id", ClientSecret: "secret", Env: "prod"})

	allowed := []string{
		"https://api.aspireapp.com/public/v1/transactions?page=2",
		"https://API.ASPIREAPP.COM/public/v1/transactions?page=3",
	}
	for _, u := range allowed {
		if err := c.sameOrigin(u); err != nil {
			t.Errorf("sameOrigin(%q) rejected a legitimate URL: %v", u, err)
		}
	}

	rejected := []string{
		"https://attacker.example/public/v1/transactions?page=2",
		"http://api.aspireapp.com/public/v1/transactions?page=2",  // downgraded to plaintext
		"https://api.aspireapp.com.attacker.example/transactions", // suffix trick
		"https://attacker.example@api.aspireapp.com.evil/x",       // userinfo trick
		"//attacker.example/transactions",                         // scheme-relative
		"file:///etc/passwd",
	}
	for _, u := range rejected {
		if err := c.sameOrigin(u); err == nil {
			t.Errorf("sameOrigin(%q) allowed a URL that should be refused", u)
		}
	}
}

func TestSandboxOriginIsIndependent(t *testing.T) {
	c := NewClient(Config{ClientID: "id", ClientSecret: "secret", Env: "sandbox"})
	if err := c.sameOrigin("https://demo-api.demo.aspireapp.com/public/v1/accounts"); err != nil {
		t.Errorf("sandbox host rejected: %v", err)
	}
	// A sandbox client must not follow a page URL onto the production host.
	if err := c.sameOrigin("https://api.aspireapp.com/public/v1/accounts"); err == nil {
		t.Error("sandbox client followed a URL onto the production host")
	}
}

// The cached bearer token must end up 0600 even when an old, loosely
// permissioned cache file is already in place.
func TestSaveCachedTokenTightensPermissions(t *testing.T) {
	dir := t.TempDir()
	// Redirect the cache. Darwin's UserCacheDir uses $HOME/Library/Caches and
	// ignores XDG_CACHE_HOME, so both have to be set for this to stay hermetic.
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))

	c := NewClient(Config{ClientID: "id", ClientSecret: "secret", Env: "prod"})
	p := c.tokenCachePath()
	if !strings.HasPrefix(p, dir) {
		t.Fatalf("cache path %q escaped the temp dir %q", p, dir)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	// Pre-existing world-readable cache, as os.WriteFile would have left it.
	if err := os.WriteFile(p, []byte(`{"access_token":"old"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	c.saveCachedToken(&cachedToken{AccessToken: "new-secret-token", TokenType: "Bearer"})

	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("token cache is mode %04o, want 0600", mode)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "new-secret-token") {
		t.Errorf("token cache was not updated: %s", b)
	}
	// No temp files left behind holding a copy of the token.
	entries, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".token-") {
			t.Errorf("leftover temp file containing a token: %s", e.Name())
		}
	}
}
