package benchmark

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSingleJobRunTransport(t *testing.T) {
	tls, err := SingleJobRun(SingleJobConfig{Client: Weaver, Target: MacOSNative, SuiteID: "s", Provider: ProviderEnv{Host: "news.example.invalid", Port: "563", TLS: true, Connections: 8}})
	if err != nil {
		t.Fatal(err)
	}
	if tls.Transport != TLS || tls.TLSValidation != TLSPublicRoots || tls.ServerLink.ID != LinkExternal || tls.ID != "s-weaver" {
		t.Fatalf("TLS run %+v", tls)
	}
	local, err := SingleJobRun(SingleJobConfig{Client: SABnzbd, Target: MacOSNative, SuiteID: "s", Provider: ProviderEnv{Host: "127.0.0.1", Port: "1119", Connections: 8}})
	if err != nil {
		t.Fatal(err)
	}
	if local.Transport != Plaintext || local.TLSValidation != TLSNotApplicable {
		t.Fatalf("loopback run %+v", local)
	}
	if _, err := SingleJobRun(SingleJobConfig{Client: Weaver, Target: MacOSNative, SuiteID: "s", Provider: ProviderEnv{Host: "news.example.invalid", Port: "119", Connections: 8}}); err == nil {
		t.Fatal("plaintext to a remote host was accepted")
	}
}

func TestRunSingleJobWithoutAdapterIsHarnessError(t *testing.T) {
	outcome := RunSingleJob(context.Background(), SingleJobConfig{
		Client: Weaver, Target: MacOSNative, SuiteID: "s", SuiteDir: t.TempDir() + "/suite",
		Provider: ProviderEnv{Host: "127.0.0.1", Port: "1119", Connections: 8}, JobTimeout: time.Minute,
	})
	if !strings.Contains(outcome.HarnessError, "no entry") || outcome.Job != nil {
		t.Fatalf("outcome %+v", outcome)
	}
}
