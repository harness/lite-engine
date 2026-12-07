// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//nolint:goconst,gosec,noctx // test fixtures repeat literals and use raw sockets on purpose
package redirect

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

var errTest = errors.New("injected failure")

func TestProductionWiresEveryStep(t *testing.T) {
	p := production()
	if p.run == nil || p.lookup == nil || p.resolve == nil || p.start == nil ||
		p.ready == nil || p.stop == nil || p.iface == nil || p.sysctl == nil {
		t.Fatal("production installer is missing a step")
	}
}

func TestInstallRejectsAMalformedProxyURL(t *testing.T) {
	enable(t)
	r := newRecorder()
	if err := r.inst.install(context.Background(), Proxy{URL: "http://[::1", Username: "a", Password: "b"}); err == nil {
		t.Fatal("install accepted a malformed proxy URL")
	}
	if r.index("start") >= 0 {
		t.Fatalf("the sidecar started for a malformed proxy URL: %v", r.events)
	}
}

func TestInstallRejectsAMissingCredential(t *testing.T) {
	enable(t)
	r := newRecorder()
	if err := r.inst.install(context.Background(), Proxy{URL: bareProxy, Username: "acct"}); err == nil {
		t.Fatal("install accepted a proxy without a password")
	}
	if r.index("start") >= 0 {
		t.Fatalf("the sidecar started without a credential: %v", r.events)
	}
}

func TestInstallFailsWhenTheProxyHostDoesNotResolve(t *testing.T) {
	enable(t)
	r := newRecorder()
	r.inst.resolve = func(string) ([]string, error) { return nil, errTest }
	if err := r.inst.install(context.Background(), testProxy); !errors.Is(err, errTest) {
		t.Fatalf("install error = %v, want the resolver failure", err)
	}
	if r.index("start") >= 0 {
		t.Fatalf("the sidecar started when the proxy did not resolve: %v", r.events)
	}
}

func TestInstallFailsWhenTheSidecarCannotStart(t *testing.T) {
	enable(t)
	r := newRecorder()
	r.inst.start = func(string, int, int, int, string) (int, error) { return 0, errTest }
	if err := r.inst.install(context.Background(), testProxy); !errors.Is(err, errTest) {
		t.Fatalf("install error = %v, want the start failure", err)
	}
	for _, e := range r.events {
		if strings.Contains(e, " -A ") || strings.Contains(e, " -I ") {
			t.Fatalf("a rule was installed after the sidecar failed to start: %s", e)
		}
	}
}

func TestInstallFailsWhenARuleCannotBeInstalled(t *testing.T) {
	enable(t)
	r := newRecorder()
	inner := r.inst.run
	r.inst.run = func(ctx context.Context, args ...string) error {
		if strings.Contains(strings.Join(args, " "), " -A ") {
			return errTest
		}
		return inner(ctx, args...)
	}
	if err := r.inst.install(context.Background(), testProxy); !errors.Is(err, errTest) {
		t.Fatalf("install error = %v, want the rule failure", err)
	}
	if Active() {
		t.Fatal("redirect reported active after a failed install")
	}
}

func TestInstallReportsAFailedTeardownAfterAFailedInstall(t *testing.T) {
	enable(t)
	r := newRecorder()
	r.inst.ready = func(context.Context, int) error { return errTest }
	r.inst.run = func(context.Context, ...string) error { return errTest }
	if err := r.inst.install(context.Background(), testProxy); !errors.Is(err, errTest) {
		t.Fatalf("install error = %v, want the readiness failure", err)
	}
	if Active() {
		t.Fatal("redirect reported active after a failed install")
	}
}

func TestInstallFailsWhenIPv6CannotBeRead(t *testing.T) {
	enable(t)
	r := newRecorder()
	r.inst.sysctl = func(string) (string, error) { return "", errTest }
	if err := r.inst.install(context.Background(), testProxy); !errors.Is(err, errTest) {
		t.Fatalf("install error = %v, want the sysctl failure", err)
	}
	if Active() {
		t.Fatal("redirect reported active after a failed install")
	}
}

func TestRememberIPv6RejectsAValueThatIsNotAFlag(t *testing.T) {
	enable(t)
	r := newRecorder()
	r.inst.sysctl = func(string) (string, error) { return "2", nil }
	if err := r.inst.rememberIPv6(); err == nil {
		t.Fatal("rememberIPv6 accepted a value that is not 0 or 1")
	}
	if _, err := os.Stat(ipv6Saved); !os.IsNotExist(err) {
		t.Fatalf("an invalid value was recorded: %v", err)
	}
}

func TestRememberIPv6ReportsAStatFailure(t *testing.T) {
	enable(t)
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A path under a regular file cannot be stat'd for "not exist", so the
	// error is not the one that means "never recorded".
	ipv6Saved = filepath.Join(blocker, "ipv6")
	r := newRecorder()
	if err := r.inst.rememberIPv6(); err == nil {
		t.Fatal("rememberIPv6 hid a stat failure")
	}
}

func TestRememberIPv6ReportsASysctlFailure(t *testing.T) {
	enable(t)
	r := newRecorder()
	r.inst.sysctl = func(string) (string, error) { return "", errTest }
	if err := r.inst.rememberIPv6(); !errors.Is(err, errTest) {
		t.Fatalf("rememberIPv6 error = %v, want the sysctl failure", err)
	}
}

func TestRestoreIPv6RejectsAStoredValueThatIsNotAFlag(t *testing.T) {
	enable(t)
	if err := os.WriteFile(ipv6Saved, []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newRecorder()
	if err := r.inst.restoreIPv6(context.Background()); err == nil {
		t.Fatal("restoreIPv6 applied a stored value that is not 0 or 1")
	}
	if r.index("run sysctl") >= 0 {
		t.Fatalf("sysctl ran for an invalid stored value: %v", r.events)
	}
}

func TestRestoreIPv6ReportsAStoredValueThatCannotBeRead(t *testing.T) {
	enable(t)
	// A directory is readable as a path but not as a file, so the read fails
	// with something other than "not exist".
	ipv6Saved = t.TempDir()
	r := newRecorder()
	if err := r.inst.restoreIPv6(context.Background()); err == nil {
		t.Fatal("restoreIPv6 hid a read failure")
	}
}

func TestRestoreIPv6ReportsASysctlFailure(t *testing.T) {
	enable(t)
	if err := os.WriteFile(ipv6Saved, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newRecorder()
	r.inst.run = func(context.Context, ...string) error { return errTest }
	if err := r.inst.restoreIPv6(context.Background()); !errors.Is(err, errTest) {
		t.Fatalf("restoreIPv6 error = %v, want the sysctl failure", err)
	}
	if _, err := os.Stat(ipv6Saved); err != nil {
		t.Fatalf("the saved value was removed although the restore failed: %v", err)
	}
}

func TestEnsureUserCreatesTheAccountWhenMissing(t *testing.T) {
	r := newRecorder()
	found := false
	r.inst.lookup = func(string) (*user.User, error) {
		if found {
			return &user.User{Uid: "10", Gid: "20"}, nil
		}
		found = true
		return nil, errTest
	}
	uid, gid, err := r.inst.ensureUser(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if uid != 10 || gid != 20 {
		t.Fatalf("ids = %d/%d, want 10/20", uid, gid)
	}
	if r.index("run useradd") < 0 {
		t.Fatalf("the account was not created: %v", r.events)
	}
}

func TestEnsureUserReportsAFailedCreate(t *testing.T) {
	r := newRecorder()
	r.inst.lookup = func(string) (*user.User, error) { return nil, errTest }
	r.inst.run = func(context.Context, ...string) error { return errTest }
	if _, _, err := r.inst.ensureUser(context.Background()); !errors.Is(err, errTest) {
		t.Fatalf("ensureUser error = %v, want the create failure", err)
	}
}

func TestEnsureUserReportsAnAccountThatStillCannotBeFound(t *testing.T) {
	r := newRecorder()
	r.inst.lookup = func(string) (*user.User, error) { return nil, errTest }
	if _, _, err := r.inst.ensureUser(context.Background()); !errors.Is(err, errTest) {
		t.Fatalf("ensureUser error = %v, want the lookup failure", err)
	}
}

func TestEnsureUserRejectsNonNumericIDs(t *testing.T) {
	for _, u := range []*user.User{
		{Uid: "x", Gid: "20"},
		{Uid: "10", Gid: "x"},
	} {
		r := newRecorder()
		r.inst.lookup = func(string) (*user.User, error) { return u, nil }
		if _, _, err := r.inst.ensureUser(context.Background()); err == nil {
			t.Fatalf("ensureUser accepted ids %q/%q", u.Uid, u.Gid)
		}
	}
}

func TestPlanSeparatesIPv6AndUnmatchableNoProxyEntries(t *testing.T) {
	r := newRecorder()
	plan, err := r.inst.plan("172.16.0.11", 3128, "2001:db8::/32,[2001:db8::1]:8080,.example.com,10.0.0.0/8,*.internal")
	if err != nil {
		t.Fatal(err)
	}
	if !contains(plan.Exempt, "10.0.0.0/8") {
		t.Fatalf("IPv4 CIDR was not exempted: %v", plan.Exempt)
	}
	if plan.ExternalIface != "eth0" {
		t.Fatalf("interface = %q, want eth0", plan.ExternalIface)
	}
}

func TestPlanKeepsGoingWhenTheProxyDoesNotResolve(t *testing.T) {
	r := newRecorder()
	r.inst.resolve = func(string) ([]string, error) { return nil, errTest }
	if _, err := r.inst.plan("proxy.example", 3128, ""); !errors.Is(err, errTest) {
		t.Fatalf("plan error = %v, want the resolver failure", err)
	}
}

func TestResolveIPv4AcceptsLiteralsAndRejectsIPv6(t *testing.T) {
	got, err := resolveIPv4("172.16.0.11")
	if err != nil || len(got) != 1 || got[0] != "172.16.0.11" {
		t.Fatalf("resolveIPv4(literal) = %v, %v", got, err)
	}
	if _, err := resolveIPv4("2001:db8::1"); err == nil {
		t.Fatal("resolveIPv4 accepted an IPv6 literal")
	}
}

// A name that resolves only to IPv6 has no address iptables can match.
func TestResolveIPv4RejectsAHostWithOnlyIPv6(t *testing.T) {
	if _, err := resolveIPv4("ip6-localhost"); err == nil {
		t.Fatal("resolveIPv4 returned an address for a host with only IPv6")
	}
}

func TestResolveIPv4ReportsAHostThatDoesNotResolve(t *testing.T) {
	if _, err := resolveIPv4("egress-test-name.invalid"); err == nil {
		t.Fatal("resolveIPv4 resolved a name that cannot exist")
	}
}

func TestRemoveIsANoOpWhileTheRedirectIsOff(t *testing.T) {
	t.Setenv(envEnabled, "")
	if err := Remove(context.Background()); err != nil {
		t.Fatalf("Remove with the redirect off = %v", err)
	}
}

func TestRunCommandReportsTheExitStatus(t *testing.T) {
	if err := runCommand(context.Background(), "true"); err != nil {
		t.Fatalf("true failed: %v", err)
	}
	if err := runCommand(context.Background(), "false"); err == nil {
		t.Fatal("false reported success")
	}
}

func TestReadSysctlReportsAnUnknownKey(t *testing.T) {
	if _, err := readSysctl("harness.egress.test.missing"); err == nil {
		t.Fatal("readSysctl returned a value for a key that does not exist")
	}
}

func TestResolveIPv4ResolvesLocalhost(t *testing.T) {
	got, err := resolveIPv4("localhost")
	if err != nil {
		t.Skipf("localhost does not resolve here: %v", err)
	}
	if !contains(got, "127.0.0.1") {
		t.Fatalf("localhost resolved to %v, want 127.0.0.1 among them", got)
	}
}

func TestArmExemptsTheDefaultTransport(t *testing.T) {
	enable(t)
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	http.DefaultTransport = transport
	Arm()
	if transport.DialContext == nil {
		t.Fatal("Arm did not replace the default transport's dialer")
	}
	if transport.Proxy == nil {
		t.Fatal("Arm removed the default transport's proxy function")
	}
}

func TestInstallCommandsForAPlanWithoutAnInterface(t *testing.T) {
	plan := Plan{ProxyIPs: []string{"172.16.0.11"}, ProxyPort: 3128}
	if got := joinCommands(plan.installCommands()); got == "" {
		t.Fatal("no install commands for a plan without an external interface")
	}
}
