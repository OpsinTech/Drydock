package runtime

import (
	"fmt"
	"net/netip"
	"os"
	"sort"
	"strings"
)

// Intranet deployments rarely have public DNS. A model endpoint or git server
// that the platform host resolves through /etc/hosts or an internal DNS server
// would fail inside the sandbox with "Stream ended without finish_reason"-class
// errors, so the two variables below carry that mapping into every sandbox.
//
// The mapping is intentionally explicit: what the platform container resolves
// is not necessarily what a sandbox should resolve, and inheriting it would make
// the same deployment behave differently on the host and in a container.
const (
	dockerSandboxExtraHostsEnv = "AGENTFLOW_DOCKER_EXTRA_HOSTS"
	dockerSandboxDNSEnv        = "AGENTFLOW_DOCKER_DNS"
)

// dockerSandboxDefaultExtraHost is added by the sandbox itself for
// conversation/relay networking; the configured list must not duplicate it.
const dockerSandboxDefaultExtraHost = "host.docker.internal:host-gateway"

func dockerSandboxNetworkTokens(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		switch r {
		case ',', ';', '\n', '\r', '\t', ' ':
			return true
		}
		return false
	})
}

func dockerSandboxHostNameValid(host string) bool {
	if host == "" || strings.HasPrefix(host, "-") {
		return false
	}
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func dockerSandboxParseHostTarget(target string) (string, bool) {
	if strings.EqualFold(target, "host-gateway") {
		return "host-gateway", true
	}
	bracketed := strings.TrimSuffix(strings.TrimPrefix(target, "["), "]")
	addr, err := netip.ParseAddr(bracketed)
	if err != nil {
		return "", false
	}
	return addr.String(), true
}

// parseDockerExtraHostEntry normalizes one `host:ip` / `host:host-gateway`
// entry into its lowercase host name and canonical `--add-host` form.
func parseDockerExtraHostEntry(token string) (host, entry string, ok bool) {
	name, target, ok := strings.Cut(strings.TrimSpace(token), ":")
	if !ok || !dockerSandboxHostNameValid(name) {
		return "", "", false
	}
	parsed, ok := dockerSandboxParseHostTarget(target)
	if !ok {
		return "", "", false
	}
	host = strings.ToLower(name)
	return host, host + ":" + parsed, true
}

func dockerSandboxDedup(entries []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	return out
}

// dockerSandboxExtraHosts parses AGENTFLOW_DOCKER_EXTRA_HOSTS. Malformed
// configuration is an error rather than silently dropped: a typo here only shows
// up much later as an unreachable model endpoint.
func dockerSandboxExtraHosts() ([]string, error) {
	var hosts []string
	for _, token := range dockerSandboxNetworkTokens(os.Getenv(dockerSandboxExtraHostsEnv)) {
		if _, entry, ok := parseDockerExtraHostEntry(token); ok {
			hosts = append(hosts, entry)
			continue
		}
		return nil, fmt.Errorf("%s: invalid host mapping %q (expected host:ip or host:host-gateway)", dockerSandboxExtraHostsEnv, token)
	}
	return dockerSandboxDedup(hosts), nil
}

// dockerSandboxDNS parses AGENTFLOW_DOCKER_DNS. Docker caps a container at three
// resolvers, so the list is taken as the complete replacement set.
func dockerSandboxDNS() ([]string, error) {
	var servers []string
	for _, token := range dockerSandboxNetworkTokens(os.Getenv(dockerSandboxDNSEnv)) {
		addr, err := netip.ParseAddr(token)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid DNS server IP %q", dockerSandboxDNSEnv, token)
		}
		servers = append(servers, addr.String())
	}
	return dockerSandboxDedup(servers), nil
}

// dockerSandboxNetworkArgs renders `--add-host`/`--dns` flags for docker create.
func dockerSandboxNetworkArgs(extraHosts, dnsServers []string, hasHostGateway bool) []string {
	var args []string
	for _, entry := range extraHosts {
		if hasHostGateway && strings.EqualFold(entry, dockerSandboxDefaultExtraHost) {
			continue
		}
		args = append(args, "--add-host", entry)
	}
	for _, server := range dnsServers {
		args = append(args, "--dns", server)
	}
	return args
}

func dockerSandboxNormalizeExtraHosts(entries []string, stripDefault bool) []string {
	kept := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		host, target, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		host = strings.ToLower(strings.TrimSpace(host))
		target = strings.TrimSpace(target)
		if strings.EqualFold(target, "host-gateway") {
			target = "host-gateway"
		}
		if host == "" || target == "" {
			continue
		}
		normalized := host + ":" + target
		if stripDefault && strings.EqualFold(normalized, dockerSandboxDefaultExtraHost) {
			continue
		}
		if _, dup := seen[normalized]; dup {
			continue
		}
		seen[normalized] = struct{}{}
		kept = append(kept, normalized)
	}
	sort.Strings(kept)
	return kept
}

func dockerSandboxDNSMatches(have, want []string) bool {
	if len(have) != len(want) {
		return false
	}
	for i := range have {
		if have[i] != want[i] {
			return false
		}
	}
	return true
}

// dockerSandboxNetworkMatches reports whether a running container already
// carries the configured intranet hosts/DNS. A mismatch lets start() recreate an
// idle container so a config change takes effect without manual cleanup.
func dockerSandboxNetworkMatches(container *dockerWorkspaceInspection, wantExtraHosts, wantDNS []string) bool {
	return dockerSandboxNetworkMatchesWithDefault(container, wantExtraHosts, wantDNS, true)
}

func dockerSandboxNetworkMatchesWithDefault(container *dockerWorkspaceInspection, wantExtraHosts, wantDNS []string, hasDefaultHostGateway bool) bool {
	if container == nil {
		return false
	}
	effectiveWant := wantExtraHosts
	if hasDefaultHostGateway {
		effectiveWant = append(append([]string(nil), wantExtraHosts...), dockerSandboxDefaultExtraHost)
	}
	have := dockerSandboxNormalizeExtraHosts(container.extraHosts, false)
	want := dockerSandboxNormalizeExtraHosts(effectiveWant, false)
	if len(have) != len(want) {
		return false
	}
	for i := range have {
		if have[i] != want[i] {
			return false
		}
	}
	return dockerSandboxDNSMatches(container.dns, wantDNS)
}
