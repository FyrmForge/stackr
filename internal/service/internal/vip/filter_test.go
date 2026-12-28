package vip

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

var testBase = Base{
	Range:     netip.MustParsePrefix("10.208.0.0/12"),
	Own:       []netip.Prefix{netip.MustParsePrefix("10.213.1.0/24"), netip.MustParsePrefix("10.213.2.0/24")},
	Cluster:   netip.MustParsePrefix("10.208.0.0/12"),
	Resolvers: []string{"192.168.1.1"},
	ProxyIP:   "172.17.0.2",
	Front:     []string{"192.168.1.100", "173.245.48.0/20"},
	PanelBind: "172.17.0.1",
	PanelPort: 8080,
}

func TestRenderFilter(t *testing.T) {
	got := Render(nil, map[string]Entry{
		"10.213.1.2": {Replicas: []string{"10.213.1.3", "10.213.1.4"}, Lan: []string{"lan:192.168.1.10:8123"}},
		"10.213.2.2": {Replicas: []string{"10.213.2.3"}, Lan: []string{"lan:10.1.2.5/24"}},
		"10.213.3.2": {Replicas: []string{"10.213.3.3"}},
	}, testBase)
	i := strings.Index(got, "*filter")
	if i < 0 {
		t.Fatalf("no filter table:\n%s", got)
	}
	want := `*filter
:STACKR-FWD - [0:0]
:STACKR-IN - [0:0]
:STACKR-XN - [0:0]
:STACKR-FWD-OWN - [0:0]
:STACKR-IN-OWN - [0:0]
:STACKR-PUB - [0:0]
:STACKR-CONN-PUBLIC - [0:0]
-A STACKR-FWD -m conntrack ! --ctstate NEW -j RETURN
-A STACKR-FWD -s 10.213.1.0/24 -j STACKR-FWD-OWN
-A STACKR-FWD -s 10.213.2.0/24 -j STACKR-FWD-OWN
-A STACKR-FWD -j RETURN
-A STACKR-FWD-OWN -d 10.213.1.0/24 -j RETURN
-A STACKR-FWD-OWN -d 10.213.2.0/24 -j RETURN
-A STACKR-FWD-OWN -j STACKR-XN
-A STACKR-FWD-OWN -d 10.208.0.0/12 -j DROP
-A STACKR-FWD-OWN -d 10.207.255.0/24 -j DROP
-A STACKR-FWD-OWN -s 10.213.1.3/32 -d 192.168.1.10/32 -p tcp --dport 8123 -j RETURN
-A STACKR-FWD-OWN -s 10.213.1.3/32 -d 192.168.1.10/32 -p udp --dport 8123 -j RETURN
-A STACKR-FWD-OWN -s 10.213.1.4/32 -d 192.168.1.10/32 -p tcp --dport 8123 -j RETURN
-A STACKR-FWD-OWN -s 10.213.1.4/32 -d 192.168.1.10/32 -p udp --dport 8123 -j RETURN
-A STACKR-FWD-OWN -s 10.213.2.3/32 -d 10.1.2.0/24 -j RETURN
-A STACKR-FWD-OWN -d 192.168.1.1/32 -p udp --dport 53 -j RETURN
-A STACKR-FWD-OWN -d 192.168.1.1/32 -p tcp --dport 53 -j RETURN
-A STACKR-FWD-OWN -d 172.17.0.2/32 -p tcp -m multiport --dports 80,443 -j ACCEPT
-A STACKR-FWD-OWN -d 192.168.1.100/32 -p tcp -m multiport --dports 80,443 -j RETURN
-A STACKR-FWD-OWN -d 173.245.48.0/20 -p tcp -m multiport --dports 80,443 -j RETURN
-A STACKR-FWD-OWN -d 10.0.0.0/8 -j DROP
-A STACKR-FWD-OWN -d 172.16.0.0/12 -j DROP
-A STACKR-FWD-OWN -d 192.168.0.0/16 -j DROP
-A STACKR-FWD-OWN -d 169.254.0.0/16 -j DROP
-A STACKR-FWD-OWN -d 100.64.0.0/10 -j DROP
-A STACKR-IN -m conntrack ! --ctstate NEW -j RETURN
-A STACKR-IN -i lo -j RETURN
-A STACKR-IN -s 10.213.1.0/24 -j STACKR-IN-OWN
-A STACKR-IN -s 10.213.2.0/24 -j STACKR-IN-OWN
-A STACKR-IN-OWN -d 192.168.1.1/32 -p udp --dport 53 -j RETURN
-A STACKR-IN-OWN -d 192.168.1.1/32 -p tcp --dport 53 -j RETURN
-A STACKR-IN-OWN -d 10.208.0.0/12 -j DROP
-A STACKR-IN-OWN -d 10.207.255.0/24 -j DROP
-A STACKR-IN-OWN -s 10.213.1.3/32 -d 192.168.1.10/32 -p tcp --dport 8123 -j RETURN
-A STACKR-IN-OWN -s 10.213.1.3/32 -d 192.168.1.10/32 -p udp --dport 8123 -j RETURN
-A STACKR-IN-OWN -s 10.213.1.4/32 -d 192.168.1.10/32 -p tcp --dport 8123 -j RETURN
-A STACKR-IN-OWN -s 10.213.1.4/32 -d 192.168.1.10/32 -p udp --dport 8123 -j RETURN
-A STACKR-IN-OWN -s 10.213.2.3/32 -d 10.1.2.0/24 -j RETURN
-A STACKR-IN-OWN -d 172.17.0.1/32 -p tcp --dport 8080 -j DROP
-A STACKR-IN-OWN -j DROP
COMMIT
`
	if got[i:] != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got[i:], want)
	}
	if strings.Contains(Render(nil, nil, Base{}), "filter") {
		t.Fatal("filter rendered without a base")
	}
}

func TestFilterTable(t *testing.T) {
	var scripts, argvs []string
	top := "" // what `iptables -S <hook> 1` prints
	tb := New()
	tb.built = true // these tests drive Set directly
	tb.Restore = func(_ context.Context, s string) error { scripts = append(scripts, s); return nil }
	deleted := map[string]bool{} // -D succeeds once per jump, then fails like iptables
	tb.Exec = func(_ context.Context, argv ...string) error {
		j := strings.Join(argv, " ")
		argvs = append(argvs, j)
		if has(argv, "-D") {
			if deleted[j] {
				return context.Canceled
			}
			deleted[j] = true
		}
		return nil
	}
	tb.Read = func(_ context.Context, argv ...string) (string, error) { return top, nil }
	ctx := context.Background()

	if err := tb.Rebuild(ctx, nil, testBase); err != nil {
		t.Fatal(err)
	}
	if err := tb.Set(ctx, "10.213.1.2", []string{"10.213.1.3"}, []string{"lan:10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scripts[1], "-s 10.213.1.3/32 -d 10.0.0.0/8 -j RETURN") {
		t.Fatalf("lan rule missing:\n%s", scripts[1])
	}
	// A replica change re-renders the lan rules.
	if err := tb.Set(ctx, "10.213.1.2", []string{"10.213.1.5"}, []string{"lan:10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if s := scripts[2]; strings.Contains(s, "10.213.1.3") || !strings.Contains(s, "-s 10.213.1.5/32 -d 10.0.0.0/8 -j RETURN") {
		t.Fatalf("replica change:\n%s", s)
	}
	// Remove drops them.
	if err := tb.Remove(ctx, "10.213.1.2"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scripts[3], "10.213.1.5/32 -d 10.0.0.0/8 -j RETURN") {
		t.Fatalf("remove kept lan rules:\n%s", scripts[3])
	}
	// Rebuild and Merge carry lan.
	if err := tb.Rebuild(ctx, map[string]Entry{"10.213.1.2": {Replicas: []string{"10.213.1.6"}, Lan: []string{"lan:10.0.0.0/24"}}}, testBase); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scripts[4], "-s 10.213.1.6/32 -d 10.0.0.0/24 -j RETURN") {
		t.Fatalf("rebuild:\n%s", scripts[4])
	}
	clear(deleted)
	if err := tb.Merge(ctx, map[string]Entry{"10.213.2.2": {Replicas: []string{"10.213.2.3"}}}, nil, testBase); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scripts[5], "10.213.1.6/32 -d 10.0.0.0/24") {
		t.Fatalf("merge dropped lan:\n%s", scripts[5])
	}

	// Jumps are asserted at position 1: missing or displaced is re-inserted.
	want := strings.Join([]string{
		"iptables -w 5 -D FORWARD -j STACKR-FWD", "iptables -w 5 -D FORWARD -j STACKR-FWD",
		"iptables -w 5 -t raw -D PREROUTING -j STACKR-RAW", "iptables -w 5 -t raw -D PREROUTING -j STACKR-RAW", "iptables -w 5 -t raw -I PREROUTING 1 -j STACKR-RAW",
		"iptables -w 5 -t nat -D POSTROUTING -j STACKR-NAT", "iptables -w 5 -t nat -D POSTROUTING -j STACKR-NAT", "iptables -w 5 -t nat -I POSTROUTING 1 -j STACKR-NAT",
		"iptables -w 5 -D DOCKER-USER -j STACKR-FWD", "iptables -w 5 -D DOCKER-USER -j STACKR-FWD", "iptables -w 5 -I DOCKER-USER 1 -j STACKR-FWD",
		"iptables -w 5 -D INPUT -j STACKR-IN", "iptables -w 5 -D INPUT -j STACKR-IN", "iptables -w 5 -I INPUT 1 -j STACKR-IN",
	}, "\n")
	if got := strings.Join(argvs[len(argvs)-14:], "\n"); got != want {
		t.Fatalf("jumps:\n%s", got)
	}
	argvs = nil
	top = "-A DOCKER-USER -j STACKR-FWD\n"
	if err := tb.Rebuild(ctx, nil, testBase); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(argvs, "\n"), "DOCKER-USER 1") {
		t.Fatalf("forward jump re-inserted though on top:\n%s", strings.Join(argvs, "\n"))
	}
}

func TestFilterRefusesBadAddress(t *testing.T) {
	tb := New()
	tb.built = true // these tests drive Set directly
	tb.Restore = func(context.Context, string) error { t.Fatal("bad input reached the script"); return nil }
	tb.Exec = func(context.Context, ...string) error { return nil }
	ctx := context.Background()
	for _, lan := range []string{"192.168.1.1\n-F", "lan:300.1.1.1", "lan:10.0.0.1:99999", "lan:::1", "lan:10.0.0.0/33"} {
		if err := tb.Set(ctx, "10.213.1.2", []string{"10.213.1.3"}, []string{lan}); err == nil {
			t.Errorf("lan %q accepted", lan)
		}
	}
	for _, b := range []Base{
		{Range: testBase.Range, Resolvers: []string{"1.1.1.1\n-F"}},
		{Range: testBase.Range, Front: []string{"x"}},
		{Range: testBase.Range, ProxyIP: "::1"},
		{Range: testBase.Range, PanelBind: "bad"},
	} {
		if err := tb.Rebuild(ctx, nil, b); err == nil {
			t.Errorf("base %+v accepted", b)
		}
	}
}

// The panel rule sits after the lan returns, so an approved range that covers
// the panel opens it, and it is on whether or not Caddy's address is known.
func TestFilterPanelLock(t *testing.T) {
	b := testBase
	b.ProxyIP = ""
	got := Render(nil, map[string]Entry{"10.213.1.2": {Replicas: []string{"10.213.1.3"}, Lan: []string{"lan:172.17.0.0/16"}}}, b)
	lan := strings.Index(got, "-A STACKR-IN-OWN -s 10.213.1.3/32 -d 172.17.0.0/16 -j RETURN")
	panel := strings.Index(got, "-A STACKR-IN-OWN -d 172.17.0.1/32 -p tcp --dport 8080 -j DROP")
	drop := strings.Index(got, "-A STACKR-IN-OWN -j DROP")
	if lan < 0 || panel < lan || drop < panel {
		t.Fatalf("order lan=%d panel=%d drop=%d:\n%s", lan, panel, drop, got)
	}
}

// An ingress worker's Caddy is on the host network: its containers reach the
// host on 80/443 before the range drop.
func TestFilterHostProxy(t *testing.T) {
	b := testBase
	b.HostProxy = true
	got := Render(nil, nil, b)
	open := strings.Index(got, "-A STACKR-IN-OWN -p tcp -m multiport --dports 80,443 -j RETURN")
	drop := strings.Index(got, "-A STACKR-IN-OWN -j DROP")
	if open < 0 || drop < open {
		t.Fatalf("open=%d drop=%d:\n%s", open, drop, got)
	}
}

// Without DOCKER-USER (a host that lacks it) the jump goes into FORWARD.
func TestFilterJumpFallsBackToForward(t *testing.T) {
	var argvs []string
	tb := New()
	tb.built = true // these tests drive Set directly
	tb.Restore = func(context.Context, string) error { return nil }
	tb.Exec = func(_ context.Context, argv ...string) error {
		argvs = append(argvs, strings.Join(argv, " "))
		if has(argv, "-S") || has(argv, "-D") {
			return context.Canceled
		}
		return nil
	}
	tb.Read = func(context.Context, ...string) (string, error) { return "", nil }
	if err := tb.Rebuild(context.Background(), nil, testBase); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(argvs, "\n"); !strings.Contains(got, "iptables -w 5 -I FORWARD 1 -j STACKR-FWD") || strings.Contains(got, "DOCKER-USER 1") {
		t.Fatalf("jumps:\n%s", got)
	}
}

// Allow gives a replica its lan rules before any VIP lists it; the VIP taking
// it over, or an empty lan, ends the early rules.
func TestAllowEarlyLan(t *testing.T) {
	var scripts []string
	tb := New()
	tb.built = true // these tests drive Set directly
	tb.Restore = func(_ context.Context, s string) error { scripts = append(scripts, s); return nil }
	tb.Exec = func(_ context.Context, argv ...string) error {
		if has(argv, "-D") {
			return context.Canceled
		}
		return nil
	}
	tb.Read = func(context.Context, ...string) (string, error) { return "", nil }
	ctx := context.Background()
	if err := tb.Rebuild(ctx, nil, testBase); err != nil {
		t.Fatal(err)
	}
	const rule = "-A STACKR-FWD-OWN -s 10.213.1.9/32 -d 192.168.1.10/32 -j RETURN"
	if err := tb.Allow(ctx, "10.213.1.9", []string{"lan:192.168.1.10"}); err != nil {
		t.Fatal(err)
	}
	if s := scripts[len(scripts)-1]; !strings.Contains(s, rule) || strings.Contains(s, "DNAT") {
		t.Fatalf("early rule:\n%s", s)
	}
	if err := tb.Allow(ctx, "10.213.1.9", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scripts[len(scripts)-1], rule) {
		t.Fatal("rule survived Allow with no lan")
	}
	must := tb.Allow(ctx, "10.213.1.9", []string{"lan:192.168.1.10"})
	if must != nil {
		t.Fatal(must)
	}
	if err := tb.Set(ctx, "10.213.1.2", []string{"10.213.1.9"}, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scripts[len(scripts)-1], rule) {
		t.Fatal("early rule outlived the VIP routing the replica")
	}
}

// Merge drops the VIPs named as gone and keeps the rest.
func TestMergeDrops(t *testing.T) {
	var scripts []string
	tb := New()
	tb.built = true // these tests drive Set directly
	tb.Restore = func(_ context.Context, s string) error { scripts = append(scripts, s); return nil }
	tb.Exec = func(context.Context, ...string) error { return nil }
	ctx := context.Background()
	if err := tb.Rebuild(ctx, map[string]Entry{
		"10.0.0.2": {Replicas: []string{"10.0.0.3"}}, "10.0.0.4": {Replicas: []string{"10.0.0.5"}},
		"10.0.0.6": {Replicas: []string{"10.0.0.7"}},
	}, Base{}); err != nil {
		t.Fatal(err)
	}
	if err := tb.Merge(ctx, map[string]Entry{"10.0.0.6": {Replicas: []string{"10.0.0.8"}}}, []string{"10.0.0.4"}, Base{}); err != nil {
		t.Fatal(err)
	}
	s := scripts[len(scripts)-1]
	if !strings.Contains(s, "-d 10.0.0.2/32") || strings.Contains(s, "-A STACKR-VIP -d 10.0.0.4/32") || !strings.Contains(s, "-X STKR-10.0.0.4") {
		t.Fatalf("merge:\n%s", s)
	}
}

// has reports whether argv carries the word w; a -t table flag shifts the
// positions, so stubs look for the verb instead of indexing.
func has(argv []string, w string) bool { return slices.Contains(argv, w) }

func TestFilterPortRules(t *testing.T) {
	filter := func(rules ...PortRule) string {
		b := testBase
		b.Ports = rules
		got := Render(nil, nil, b)
		_, rest, _ := strings.Cut(got, "*filter")
		return "*filter" + rest
	}
	pub := func(s string) []string {
		var out []string
		for _, l := range strings.Split(s, "\n") {
			if strings.HasPrefix(l, "-A STACKR-PUB ") || l == ":STACKR-PUB - [0:0]" || strings.Contains(l, "-j STACKR-PUB") {
				out = append(out, l)
			}
		}
		return out
	}
	ps := func(s ...string) []netip.Prefix {
		var out []netip.Prefix
		for _, x := range s {
			out = append(out, netip.MustParsePrefix(x))
		}
		return out
	}

	// no rule: no jump, every port stays open; the chain is still declared, so
	// a restore flushes the rules of a port that was just closed to nobody
	if got := pub(filter()); !slices.Equal(got, []string{":STACKR-PUB - [0:0]"}) {
		t.Errorf("no rules rendered %q", got)
	}

	// two sources, a udp port, a closed rule; ports in order, the jump
	// directly after the established return
	got := filter(
		PortRule{Proto: "udp", Port: 5353, Sources: ps("198.51.100.7/32")},
		PortRule{Proto: "tcp", Port: 5432, Sources: ps("203.0.113.0/24", "198.51.100.7/32")},
		PortRule{Proto: "tcp", Port: 9000, Closed: true, Sources: ps("10.0.0.1/32")},
	)
	want := []string{
		":STACKR-PUB - [0:0]",
		"-A STACKR-FWD -m conntrack --ctstate DNAT ! --ctorigdst 10.208.0.0/12 -j STACKR-PUB",
		"-A STACKR-PUB -p udp -m conntrack --ctorigdstport 5353 -s 198.51.100.7/32 -j RETURN",
		"-A STACKR-PUB -p udp -m conntrack --ctorigdstport 5353 -j DROP",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 5432 -s 203.0.113.0/24 -j RETURN",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 5432 -s 198.51.100.7/32 -j RETURN",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 5432 -j DROP",
		"-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 9000 -j DROP",
	}
	if !slices.Equal(pub(got), want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(pub(got), "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(got, "-A STACKR-FWD -m conntrack ! --ctstate NEW -j RETURN\n-A STACKR-FWD -m conntrack --ctstate DNAT") {
		t.Errorf("the jump is not directly after the established return:\n%s", got)
	}

	// refused: a bad protocol, an IPv6 source
	for _, r := range []PortRule{
		{Proto: "icmp", Port: 1},
		{Proto: "tcp", Port: 0},
		{Proto: "tcp", Port: 5432, Sources: ps("2001:db8::/32")},
	} {
		b := testBase
		b.Ports = []PortRule{r}
		if err := b.check(); err == nil {
			t.Errorf("rule %+v passed the check", r)
		}
	}
}

// A hook failure after Restore succeeded keeps the new early entry: memory
// matches the rules in place, so the next Rebuild does not render the old one.
// A failed Restore still rolls it back.
func TestAllowKeepsEntryWhenOnlyAHookFails(t *testing.T) {
	tb := New()
	tb.built = true
	tb.Restore = func(context.Context, string) error { return nil }
	tb.Read = func(context.Context, ...string) (string, error) { return "", nil }
	tb.Exec = func(_ context.Context, argv ...string) error {
		if has(argv, "-D") || has(argv, "-C") {
			return context.Canceled
		}
		if has(argv, "-I") {
			return errors.New("xtables busy")
		}
		return nil
	}
	ctx := context.Background()
	if err := tb.Allow(ctx, "10.213.1.9", []string{"lan:192.168.1.10"}); err == nil {
		t.Fatal("the hook failure was not reported")
	}
	if len(tb.EarlyKeys()) != 1 {
		t.Fatalf("the entry was rolled back though the rules are in place: %v", tb.EarlyKeys())
	}
	tb.Restore = func(context.Context, string) error { return errors.New("restore failed") }
	if err := tb.Allow(ctx, "10.213.1.10", []string{"lan:192.168.1.10"}); err == nil || len(tb.EarlyKeys()) != 1 {
		t.Fatalf("a failed Restore kept its entry: %v %v", err, tb.EarlyKeys())
	}
}

// Two installs and one tile network on a node: each connector network may
// reach its own gateway on the API port, ahead of the cluster drops and the
// final drop to the host; every other source is dropped on that port first.
func TestRenderConnectorAPI(t *testing.T) {
	b := testBase
	b.Own = []netip.Prefix{netip.MustParsePrefix("10.213.1.0/24"), netip.MustParsePrefix("10.213.8.0/29"), netip.MustParsePrefix("10.213.9.0/29")}
	// given out of order: the rules come out sorted
	b.Connectors = []ConnNet{
		{Subnet: netip.MustParsePrefix("10.213.9.0/29"), Gateway: netip.MustParseAddr("10.213.9.1")},
		{Subnet: netip.MustParsePrefix("10.213.8.0/29"), Gateway: netip.MustParseAddr("10.213.8.1")},
	}
	b.ConnectorPort = 7411
	got := Render(nil, nil, b)
	want := `-A STACKR-IN -i lo -j RETURN
-A STACKR-IN -d 10.213.8.1/32 -p tcp --dport 7411 ! -s 10.213.8.0/29 -j DROP
-A STACKR-IN -d 10.213.8.1/32 -p tcp --dport 7411 ! -i br-+ -j DROP
-A STACKR-IN -d 10.213.9.1/32 -p tcp --dport 7411 ! -s 10.213.9.0/29 -j DROP
-A STACKR-IN -d 10.213.9.1/32 -p tcp --dport 7411 ! -i br-+ -j DROP
-A STACKR-IN -s 10.213.1.0/24 -j STACKR-IN-OWN
-A STACKR-IN -s 10.213.8.0/29 -j STACKR-IN-OWN
-A STACKR-IN -s 10.213.9.0/29 -j STACKR-IN-OWN
-A STACKR-IN-OWN -i br-+ -s 10.213.8.0/29 -d 10.213.8.1/32 -p tcp --dport 7411 -j ACCEPT
-A STACKR-IN-OWN -i br-+ -s 10.213.9.0/29 -d 10.213.9.1/32 -p tcp --dport 7411 -j ACCEPT
-A STACKR-IN-OWN -d 192.168.1.1/32 -p udp --dport 53 -j RETURN
-A STACKR-IN-OWN -d 192.168.1.1/32 -p tcp --dport 53 -j RETURN
-A STACKR-IN-OWN -d 10.208.0.0/12 -j DROP
`
	if !strings.Contains(got, want) {
		t.Fatalf("connector rules not as wanted:\n%s", got)
	}
	// The opening is in STACKR-IN-OWN only (traffic to the host) and is an
	// ACCEPT, so a host whose INPUT policy drops still lets the call in; the
	// forward chain gets nothing, and the final drop is still last.
	if strings.Contains(got, "STACKR-FWD-OWN -s 10.213.8.0/29 -d") || strings.Contains(got, "STACKR-FWD-OWN -i br-+") {
		t.Fatalf("a connector rule leaked into the forward chain:\n%s", got)
	}
	if strings.Contains(got, "7411 -j RETURN") {
		t.Fatalf("a connector opening returns to the host's rules instead of accepting:\n%s", got)
	}
	if n := strings.Count(got, "7411 -j ACCEPT"); n != 2 {
		t.Fatalf("%d accepts on the API port, want one per install:\n%s", n, got)
	}
	lines := strings.Split(got, "\n")
	last := slices.Index(lines, "-A STACKR-IN-OWN -j DROP")
	if open := slices.Index(lines, "-A STACKR-IN-OWN -i br-+ -s 10.213.9.0/29 -d 10.213.9.1/32 -p tcp --dport 7411 -j ACCEPT"); open < 0 || open > last {
		t.Fatalf("the opening is not above the final drop:\n%s", got)
	}
	// no port, no rules; a gateway outside its subnet is refused
	b.ConnectorPort = 0
	if strings.Contains(Render(nil, nil, b), "7411") {
		t.Fatal("rules rendered with no port")
	}
	b.ConnectorPort = 7411
	b.Connectors = []ConnNet{{Subnet: netip.MustParsePrefix("10.213.8.0/29"), Gateway: netip.MustParseAddr("10.213.9.1")}}
	if err := b.check(); err == nil {
		t.Fatal("a gateway outside the subnet passed the check")
	}
}

func TestFilterLifecycleStorage(t *testing.T) {
	b := testBase
	b.Own = []netip.Prefix{netip.MustParsePrefix("10.213.8.0/29")}
	b.Connectors = []ConnNet{{
		Subnet: b.Own[0], Gateway: netip.MustParseAddr("10.213.8.1"), StorageOnly: true,
	}}
	b.ConnectorPort = 7411
	got := Render(nil, nil, b)
	fwd := "-A STACKR-FWD -s 10.213.8.0/29 -j DROP\n" +
		"-A STACKR-FWD -d 10.213.8.0/29 -j DROP\n" +
		"-A STACKR-FWD -m conntrack ! --ctstate NEW -j RETURN\n"
	in := "-A STACKR-IN -i br-+ -s 10.213.8.0/29 -d 10.213.8.1/32 -p tcp --dport 7411 -j ACCEPT\n" +
		"-A STACKR-IN -i br-+ -s 10.213.8.0/29 -m conntrack --ctstate ESTABLISHED,RELATED --ctdir REPLY -j RETURN\n" +
		"-A STACKR-IN -s 10.213.8.0/29 -j DROP\n" +
		"-A STACKR-IN -m conntrack ! --ctstate NEW -j RETURN\n"
	if !strings.Contains(got, fwd) || !strings.Contains(got, in) {
		t.Fatalf("storage network could escape into generic rules:\n%s", got)
	}
}

func TestFilterLifecyclePublicInternet(t *testing.T) {
	b := testBase
	b.Own = []netip.Prefix{netip.MustParsePrefix("10.213.8.0/29")}
	b.Connectors = []ConnNet{{
		Subnet: b.Own[0], Gateway: netip.MustParseAddr("10.213.8.1"), PublicInternet: true,
	}}
	b.ConnectorLANs = []netip.Prefix{netip.MustParsePrefix("45.55.18.0/24")}
	b.ConnectorPort = 7411
	b.Private = []PrivateListener{{
		Subnet: b.Own[0], Addr: netip.MustParseAddr("10.213.8.6"), Source: netip.MustParseAddr("10.213.8.2"), Port: 8443,
	}}
	b.HostProxy = true
	b.WGIface = "wg-test"
	got := Render(nil, nil, b)
	lines := strings.Split(got, "\n")
	request := slices.Index(lines, "-A STACKR-FWD -i br-+ -s 10.213.8.2/32 -d 10.213.8.6/32 -p tcp --dport 8443 -j ACCEPT")
	reply := slices.Index(lines, "-A STACKR-FWD -i br-+ -o br-+ -s 10.213.8.6/32 -d 10.213.8.2/32 -p tcp --sport 8443 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT")
	listenerDrop := slices.Index(lines, "-A STACKR-FWD -d 10.213.8.6/32 -j DROP")
	publicOnly := slices.Index(lines, "-A STACKR-FWD -s 10.213.8.0/29 -g STACKR-CONN-PUBLIC")
	if request < 0 || request >= reply || reply >= listenerDrop || listenerDrop >= publicOnly {
		t.Fatalf("private traffic and egress rules are out of order:\n%s", got)
	}
	for _, rule := range []string{
		"-A STACKR-FWD -s 10.213.8.0/29 -g STACKR-CONN-PUBLIC",
		"-A STACKR-FWD -d 10.213.8.0/29 -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN",
		"-A STACKR-FWD -d 10.213.8.0/29 -j DROP",
		"-A STACKR-CONN-PUBLIC -m conntrack --ctstate DNAT -j DROP",
		"-A STACKR-CONN-PUBLIC -o wg-test -j DROP",
		"-A STACKR-CONN-PUBLIC -d 10.208.0.0/12 -j DROP",
		"-A STACKR-CONN-PUBLIC -d 169.254.0.0/16 -j DROP",
		"-A STACKR-CONN-PUBLIC -d 192.168.0.0/16 -j DROP",
		"-A STACKR-CONN-PUBLIC -d 45.55.18.0/24 -j DROP",
		"-A STACKR-CONN-PUBLIC -j RETURN",
		"-A STACKR-IN -i br-+ -s 10.213.8.0/29 -d 10.213.8.1/32 -p tcp --dport 7411 -j ACCEPT\n" +
			"-A STACKR-IN -i br-+ -s 10.213.8.0/29 -m conntrack --ctstate ESTABLISHED,RELATED --ctdir REPLY -j RETURN\n" +
			"-A STACKR-IN -s 10.213.8.0/29 -j DROP",
	} {
		if !strings.Contains(got, rule+"\n") {
			t.Errorf("missing rule %q", rule)
		}
	}
}

func TestRenderClosedRules(t *testing.T) {
	b := testBase
	b.Closed = []netip.Prefix{netip.MustParsePrefix("10.213.2.192/26")}
	b.Resolvers = []string{"192.168.1.1"}
	got := Render(nil, map[string]Entry{
		"10.213.2.2": {Replicas: []string{"10.213.2.3"}, Lan: []string{"lan:10.1.2.5/24"}},
	}, b)
	idx := func(rule string) int {
		i := strings.Index(got, rule+"\n")
		if i < 0 {
			t.Fatalf("missing %q in:\n%s", rule, got)
		}
		return i
	}
	drop := idx("-A STACKR-FWD-OWN -s 10.213.2.192/26 -j DROP")
	for _, before := range []string{
		"-A STACKR-FWD-OWN -d 10.213.2.0/24 -j RETURN",
		"-A STACKR-FWD-OWN -j STACKR-XN",
		"-A STACKR-FWD-OWN -s 10.213.2.3/32 -d 10.1.2.0/24 -j RETURN",
	} {
		if idx(before) > drop {
			t.Errorf("%q must come before the closed drop", before)
		}
	}
	for _, after := range []string{
		"-A STACKR-FWD-OWN -d 192.168.1.1/32 -p udp --dport 53 -j RETURN",
		"-A STACKR-FWD-OWN -d 172.17.0.2/32 -p tcp -m multiport --dports 80,443 -j ACCEPT",
		"-A STACKR-FWD-OWN -d 192.168.1.100/32 -p tcp -m multiport --dports 80,443 -j RETURN",
	} {
		if idx(after) < drop {
			t.Errorf("%q must come after the closed drop", after)
		}
	}
	for _, proto := range []string{"udp", "tcp"} {
		d := idx("-A STACKR-IN-OWN -s 10.213.2.192/26 -d 192.168.1.1/32 -p " + proto + " --dport 53 -j DROP")
		if r := idx("-A STACKR-IN-OWN -d 192.168.1.1/32 -p " + proto + " --dport 53 -j RETURN"); d > r {
			t.Errorf("%s dns drop after its return", proto)
		}
	}
	// a layout 1 network (no Closed) gets no closed rules
	none := Render(nil, nil, testBase)
	if strings.Contains(none, "/26") || strings.Contains(none, "--dport 53 -j DROP") {
		t.Errorf("layout 1 base rendered closed rules:\n%s", none)
	}
}

// The private listener on a bridged proxy (the controller): the connector's
// bridge reaches the one port, nothing else reaches the address, both above
// every own-network rule. On a host networked proxy (a worker) the gateway
// takes the same one port from the bridge, and 80 and 443 are dropped from
// it before the host proxy's own return.
func TestRenderPrivateListener(t *testing.T) {
	sub := netip.MustParsePrefix("10.213.8.0/29")
	b := testBase
	b.Own = []netip.Prefix{netip.MustParsePrefix("10.213.1.0/24"), sub}
	b.Private = []PrivateListener{{Subnet: sub, Addr: netip.MustParseAddr("10.213.8.6"), Source: netip.MustParseAddr("10.213.8.2"), Port: 8443}}
	got := Render(nil, nil, b)
	want := `-A STACKR-FWD -i br-+ -s 10.213.8.2/32 -d 10.213.8.6/32 -p tcp --dport 8443 -j ACCEPT
-A STACKR-FWD -i br-+ -o br-+ -s 10.213.8.6/32 -d 10.213.8.2/32 -p tcp --sport 8443 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT
-A STACKR-FWD -d 10.213.8.6/32 -j DROP
-A STACKR-FWD -m conntrack ! --ctstate NEW -j RETURN
`
	if !strings.Contains(got, want) {
		t.Fatalf("bridged rules not as wanted:\n%s", got)
	}
	if lines := strings.Split(got, "\n"); slices.Index(lines, "-A STACKR-FWD -d 10.213.8.6/32 -j DROP") > slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "-A STACKR-FWD -s 10.213.1.0/24 -j") }) {
		t.Fatalf("the drop is not above the own-network rules:\n%s", got)
	}
	if strings.Contains(got, "STACKR-IN -d 10.213.8.6") {
		t.Fatalf("a bridged proxy got host rules:\n%s", got)
	}

	b.Private = []PrivateListener{{Subnet: sub, Addr: netip.MustParseAddr("10.213.8.1"), Source: netip.MustParseAddr("10.213.8.2"), Port: 8443, HostNet: true}}
	b.HostProxy = true
	got = Render(nil, nil, b)
	want = `-A STACKR-IN -i br-+ -s 10.213.8.2/32 -d 10.213.8.1/32 -p tcp --dport 8443 -j ACCEPT
-A STACKR-IN -d 10.213.8.1/32 -p tcp --dport 8443 -j DROP
-A STACKR-IN -s 10.213.8.0/29 -p tcp -m multiport --dports 80,443 -j DROP
-A STACKR-IN -m conntrack ! --ctstate NEW -j RETURN
`
	if !strings.Contains(got, want) {
		t.Fatalf("host rules not as wanted:\n%s", got)
	}
	if strings.Contains(got, "-d 10.213.8.1/32 -j DROP") || strings.Contains(got, "--sport 8443") {
		t.Fatalf("a host networked proxy got the bridged drop:\n%s", got)
	}
	if lines := strings.Split(got, "\n"); slices.Index(lines, "-A STACKR-IN -s 10.213.8.0/29 -p tcp -m multiport --dports 80,443 -j DROP") > slices.Index(lines, "-A STACKR-IN-OWN -p tcp -m multiport --dports 80,443 -j RETURN") {
		t.Fatalf("the 80/443 drop is not before the host proxy return:\n%s", got)
	}
	// An address outside its network is refused.
	b.Private = []PrivateListener{{Subnet: sub, Addr: netip.MustParseAddr("10.213.9.1"), Port: 8443}}
	if err := b.check(); err == nil {
		t.Fatal("an address outside the subnet passed the check")
	}
	// None: nothing changes.
	b.Private = nil
	if strings.Contains(Render(nil, nil, b), "8443") {
		t.Fatal("rules rendered with no listener")
	}
}

// Only the connector's own address reaches the private listener, not the
// rest of its block; with no known address nothing does.
func TestPrivateListenerMatchesTheConnectorAddress(t *testing.T) {
	sub := netip.MustParsePrefix("10.213.8.0/29")
	b := testBase
	b.Own = []netip.Prefix{netip.MustParsePrefix("10.213.1.0/24"), sub}
	for _, host := range []bool{false, true} {
		addr := "10.213.8.6"
		if host {
			addr = "10.213.8.1"
		}
		b.Private = []PrivateListener{{Subnet: sub, Addr: netip.MustParseAddr(addr), Source: netip.MustParseAddr("10.213.8.3"), Port: 8443, HostNet: host}}
		got := Render(nil, nil, b)
		if strings.Contains(got, "-s 10.213.8.0/29 -d "+addr) || strings.Contains(got, "! -s 10.213.8.0/29") {
			t.Errorf("host=%t: a subnet wide match is left:\n%s", host, got)
		}
		if !strings.Contains(got, "-s 10.213.8.3/32") {
			t.Errorf("host=%t: no match on the connector address:\n%s", host, got)
		}
		b.Private[0].Source = netip.Addr{}
		got = Render(nil, nil, b)
		if strings.Contains(got, "--dport 8443 -j ACCEPT") || strings.Contains(got, "--sport 8443") {
			t.Errorf("host=%t: an accept without a known source:\n%s", host, got)
		}
		if !strings.Contains(got, "-d "+addr+"/32") {
			t.Errorf("host=%t: no drop without a source:\n%s", host, got)
		}
	}
	b.Private = []PrivateListener{{Subnet: sub, Addr: netip.MustParseAddr("10.213.8.6"), Source: netip.MustParseAddr("10.213.9.3"), Port: 8443}}
	if err := b.check(); err == nil {
		t.Fatal("a source outside the block passed the check")
	}
}
