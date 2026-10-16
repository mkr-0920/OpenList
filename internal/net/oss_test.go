package net

import (
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
)

func TestNewOSSClientUsesEnvironmentHTTPSProxy(t *testing.T) {
	// ProxyFromEnvironment caches the environment on its first call. Isolate
	// this check from requests made by other tests in this package.
	if os.Getenv("OPENLIST_OSS_PROXY_TEST") != "1" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(executable, "-test.run=^TestNewOSSClientUsesEnvironmentHTTPSProxy$")
		cmd.Env = append(os.Environ(), "OPENLIST_OSS_PROXY_TEST=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated proxy check failed: %v\n%s", err, output)
		}
		return
	}
	oldConf := conf.Conf
	conf.Conf = conf.DefaultConfig("data")
	defer func() {
		conf.Conf = oldConf
	}()

	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	t.Setenv("NO_PROXY", "")
	if runtime.GOOS != "windows" {
		t.Setenv("http_proxy", "")
		t.Setenv("https_proxy", "")
		t.Setenv("no_proxy", "")
	}

	client, err := NewOSSClient("https://oss-cn-hangzhou.aliyuncs.com", "test-access-key", "test-access-secret")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if client.HTTPClient == nil {
		t.Fatal("expected OSS client to use a custom HTTP client")
	}

	safe, ok := client.HTTPClient.Transport.(*safeTransport)
	if !ok {
		t.Fatalf("expected metadata-protected transport, got %T", client.HTTPClient.Transport)
	}
	transport, ok := safe.base.(*http.Transport)
	if !ok {
		t.Fatalf("expected underlying *http.Transport, got %T", safe.base)
	}

	if transport.Proxy == nil {
		t.Fatal("expected proxy function to be configured")
	}

	req := &http.Request{URL: &url.URL{Scheme: "https", Host: "oss-cn-hangzhou.aliyuncs.com"}}
	proxyURL, err := transport.Proxy(req)
	if err != nil {
		t.Fatalf("expected no proxy lookup error, got %v", err)
	}
	if proxyURL == nil {
		t.Fatal("expected HTTPS proxy to be used")
	}
	if got, want := proxyURL.String(), "http://127.0.0.1:7890"; got != want {
		t.Fatalf("expected proxy %q, got %q", want, got)
	}
}
