package configv2

import (
	"strings"
	"testing"
)

func vtcpTarget(vhost, alias, port string) EndpointSpec {
	return EndpointSpec{
		Kind:      EndpointVNet,
		Scheme:    "vtcp",
		Host:      vhost + "." + alias,
		VHostname: vhost,
		Alias:     alias,
		Port:      port,
		RawURL:    "vtcp://" + vhost + "." + alias + ":" + port + "?authcode=x",
	}
}

func depTunnel(name, vhost, alias, port string) TunnelSpec {
	return TunnelSpec{
		ID:     "id-" + name,
		Name:   name,
		Listen: EndpointSpec{Kind: EndpointNet, Scheme: "tcp", Host: "127.0.0.1", Port: "10000"},
		Target: vtcpTarget(vhost, alias, port),
	}
}

func depConfig() *CanonicalConfig {
	return &CanonicalConfig{
		Links: map[string]LinkSpec{
			"office": {Alias: "office", As: "pc-01"},
			"home":   {Alias: "home", As: "macbook"},
		},
		Tunnels: []TunnelSpec{
			depTunnel("access-corp-db", "db", "office", "3306"),
			// 同一 Node 被两个 tunnel 引用：Node 只出现一次由观测层去重，
			// 配置推导按 tunnel 各产生一条 dependency。
			depTunnel("access-corp-db-2", "DB", "office", "3306"),
			depTunnel("access-home-nas", "nas", "home", "80"),
			depTunnel("self-loop", "PC-01", "office", "9999"),
			depTunnel("local-target", "local", "office", "9999"),
			depTunnel("vip-target", "7", "office", "9998"),
			depTunnel("invalid-domain", "a.b", "office", "9997"),
			// listen 是 vtcp，但 target 是物理 tcp：不产生依赖，也绝不看 listen host。
			{
				ID:   "id-share-web",
				Name: "share-web",
				Listen: EndpointSpec{
					Kind: EndpointVNet, Scheme: "vtcp", Host: "pc-01.office",
					VHostname: "pc-01", Alias: "office", Port: "80",
					RawURL: "vtcp://pc-01.office:80?authcode=x",
				},
				Target: EndpointSpec{Kind: EndpointNet, Scheme: "tcp", Host: "127.0.0.1", Port: "3000"},
			},
		},
	}
}

func TestDeriveNodeDependencies(t *testing.T) {
	deps := DeriveNodeDependencies(depConfig())
	byName := make(map[string]NodeDependency, len(deps))
	for _, d := range deps {
		if _, dup := byName[d.TunnelName]; dup {
			t.Fatalf("duplicate dependency for tunnel %q", d.TunnelName)
		}
		byName[d.TunnelName] = d
	}

	cases := []struct {
		name    string
		kind    NodeDependencyKind
		network string
		domain  string
		port    uint16
		reason  string
		wantDep bool
	}{
		{name: "access-corp-db", kind: NodeDependencyRemote, network: "office", domain: "db", port: 3306, wantDep: true},
		{name: "access-corp-db-2", kind: NodeDependencyRemote, network: "office", domain: "db", port: 3306, wantDep: true},
		{name: "access-home-nas", kind: NodeDependencyRemote, network: "home", domain: "nas", port: 80, wantDep: true},
		{name: "self-loop", kind: NodeDependencySelf, network: "office", domain: "pc-01", port: 9999, wantDep: true},
		{name: "local-target", kind: NodeDependencySelf, network: "office", domain: "pc-01", port: 9999, wantDep: true},
		{name: "vip-target", kind: NodeDependencyUnsupported, network: "office", domain: "7", port: 9998, reason: NodeDependencyReasonVirtualIP, wantDep: true},
		{name: "invalid-domain", kind: NodeDependencyUnsupported, network: "office", domain: "a.b", port: 9997, reason: NodeDependencyReasonInvalidDomain, wantDep: true},
		{name: "share-web", wantDep: false},
	}
	for _, tc := range cases {
		got, ok := byName[tc.name]
		if ok != tc.wantDep {
			t.Errorf("%s: dependency present=%v, want %v", tc.name, ok, tc.wantDep)
			continue
		}
		if !tc.wantDep {
			continue
		}
		if got.Kind != tc.kind || got.Network != tc.network || got.Domain != tc.domain || got.Port != tc.port || got.Reason != tc.reason {
			t.Errorf("%s: got %+v, want kind=%s network=%s domain=%s port=%d reason=%s",
				tc.name, got, tc.kind, tc.network, tc.domain, tc.port, tc.reason)
		}
	}
}

func TestDeriveNodeDependencyMissingLink(t *testing.T) {
	cfg := &CanonicalConfig{
		Links: map[string]LinkSpec{"office": {Alias: "office", As: "pc-01"}},
	}
	dep, ok := DeriveTunnelNodeDependency(cfg, depTunnel("ghost", "db", "ghost", "3306"))
	if !ok {
		t.Fatal("vtcp target must produce a dependency")
	}
	if dep.Kind != NodeDependencyUnsupported || dep.Reason != NodeDependencyReasonMissingLink {
		t.Fatalf("got %+v, want unsupported/missing_link", dep)
	}
	if dep.Network != "ghost" || dep.Domain != "db" {
		t.Fatalf("unexpected ref: %+v", dep)
	}
}

func TestDeriveNodeDependencyNonVNetTarget(t *testing.T) {
	cfg := &CanonicalConfig{}
	spec := TunnelSpec{Name: "plain", Target: EndpointSpec{Kind: EndpointNet, Scheme: "tcp", Host: "127.0.0.1", Port: "80"}}
	if _, ok := DeriveTunnelNodeDependency(cfg, spec); ok {
		t.Fatal("tcp target must not produce a node dependency")
	}
}

func TestIsFlexDomain(t *testing.T) {
	valid := []string{"db", "a", "a-b_c", strings.Repeat("a", 63)}
	for _, d := range valid {
		if !IsFlexDomain(d) {
			t.Errorf("%q should be a valid flex domain", d)
		}
	}
	invalid := []string{
		"", "local", "localhost", strings.Repeat("a", 64),
		"-a", "a-", "_a", "a_", "a.b", "A", "a b", "节点",
	}
	for _, d := range invalid {
		if IsFlexDomain(d) {
			t.Errorf("%q should be an invalid flex domain", d)
		}
	}
}

func TestListenHostMismatches(t *testing.T) {
	cfg := &CanonicalConfig{
		Links: map[string]LinkSpec{"office": {Alias: "office", As: "pc-01"}},
		Tunnels: []TunnelSpec{
			{
				Name:   "matching",
				Listen: EndpointSpec{Kind: EndpointVNet, Scheme: "vtcp", VHostname: "PC-01", Alias: "office", Port: "80"},
			},
			{
				Name:   "mismatch",
				Listen: EndpointSpec{Kind: EndpointVNet, Scheme: "vtcp", VHostname: "pc-02", Alias: "office", Port: "81"},
			},
			{
				Name:   "physical",
				Listen: EndpointSpec{Kind: EndpointNet, Scheme: "tcp", Host: "127.0.0.1", Port: "82"},
			},
		},
	}
	got := ListenHostMismatches(cfg)
	if len(got) != 1 || got[0].TunnelName != "mismatch" || got[0].LocalAs != "pc-01" {
		t.Fatalf("unexpected mismatches: %+v", got)
	}
}
