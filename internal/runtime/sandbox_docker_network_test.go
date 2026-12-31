package runtime

import (
	"slices"
	"testing"
)

func TestDockerSandboxExtraHostsAndDNS(t *testing.T) {
	t.Run("extra hosts", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			value string
			want  []string
		}{
			{name: "empty", value: "", want: nil},
			{name: "single ipv4", value: "llm.intra.example:10.0.0.20", want: []string{"llm.intra.example:10.0.0.20"}},
			{name: "comma separated", value: "git.intra.example:10.0.0.10,llm.intra.example:10.0.0.20", want: []string{"git.intra.example:10.0.0.10", "llm.intra.example:10.0.0.20"}},
			{name: "whitespace and newlines", value: " a.example:1.2.3.4;\nb.example:5.6.7.8\t c.example:host-gateway ", want: []string{"a.example:1.2.3.4", "b.example:5.6.7.8", "c.example:host-gateway"}},
			{name: "uppercase host and host gateway", value: "LLM.Intra.Example:Host-Gateway", want: []string{"llm.intra.example:host-gateway"}},
			{name: "ipv6", value: "v6.example:[fd00::1]", want: []string{"v6.example:fd00::1"}},
			{name: "deduplicated", value: "a.example:1.2.3.4,A.Example:1.2.3.4,b.example:1.2.3.4", want: []string{"a.example:1.2.3.4", "b.example:1.2.3.4"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(dockerSandboxExtraHostsEnv, tc.value)
				got, err := dockerSandboxExtraHosts()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(got) != len(tc.want) || !slices.Equal(got, tc.want) {
					t.Fatalf("extra hosts = %v, want %v", got, tc.want)
				}
			})
		}

		for _, value := range []string{
			"--privileged:1.2.3.4",
			"bad/host:1.2.3.4",
			"llm.example:not-an-ip",
			"no-colon",
			":1.2.3.4",
			"llm.example:",
		} {
			t.Run("invalid "+value, func(t *testing.T) {
				t.Setenv(dockerSandboxExtraHostsEnv, value)
				if _, err := dockerSandboxExtraHosts(); err == nil {
					t.Fatalf("%q was accepted", value)
				}
			})
		}
	})

	t.Run("dns", func(t *testing.T) {
		t.Setenv(dockerSandboxDNSEnv, "10.0.0.53, 10.0.0.54;10.0.0.53")
		got, err := dockerSandboxDNS()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := []string{"10.0.0.53", "10.0.0.54"}; !slices.Equal(got, want) {
			t.Fatalf("dns = %v, want %v", got, want)
		}

		t.Setenv(dockerSandboxDNSEnv, "not-an-ip")
		if _, err := dockerSandboxDNS(); err == nil {
			t.Fatal("invalid DNS accepted")
		}
	})
}

func TestDockerSandboxNetworkArgsAndBuildArgs(t *testing.T) {
	if got := dockerSandboxNetworkArgs(nil, nil, false); len(got) != 0 {
		t.Fatalf("empty args = %v", got)
	}
	got := dockerSandboxNetworkArgs([]string{"llm.example:10.0.0.20", "git.example:10.0.0.10"}, []string{"10.0.0.53"}, false)
	want := []string{"--add-host", "llm.example:10.0.0.20", "--add-host", "git.example:10.0.0.10", "--dns", "10.0.0.53"}
	if !slices.Equal(got, want) {
		t.Fatalf("args = %v, want %v", got, want)
	}

	// The sandbox already passes host-gateway for relay networking; repeating it
	// makes docker create fail.
	got = dockerSandboxNetworkArgs([]string{dockerSandboxDefaultExtraHost, "llm.example:10.0.0.20"}, nil, true)
	if want := []string{"--add-host", "llm.example:10.0.0.20"}; !slices.Equal(got, want) {
		t.Fatalf("dedup args = %v, want %v", got, want)
	}

	t.Run("build args carry add-host", func(t *testing.T) {
		t.Setenv(dockerSandboxExtraHostsEnv, "mirror.example:10.0.0.30")
		got := dockerBuildArgs("img:test", "/ctx")
		want := []string{"build", "--add-host", "mirror.example:10.0.0.30", "-t", "img:test", "/ctx"}
		if !slices.Equal(got, want) {
			t.Fatalf("build args = %v, want %v", got, want)
		}
	})

	t.Run("build args unchanged without config", func(t *testing.T) {
		t.Setenv(dockerSandboxExtraHostsEnv, "")
		got := dockerBuildArgs("img:test", "/ctx")
		want := []string{"build", "-t", "img:test", "/ctx"}
		if !slices.Equal(got, want) {
			t.Fatalf("build args = %v, want %v", got, want)
		}
	})
}

func TestDockerSandboxNetworkMatches(t *testing.T) {
	base := &dockerWorkspaceInspection{extraHosts: []string{dockerSandboxDefaultExtraHost}}

	t.Run("unset config matches default container", func(t *testing.T) {
		if !dockerSandboxNetworkMatches(base, nil, nil) {
			t.Fatal("default container should match empty config")
		}
	})

	t.Run("nil container never matches", func(t *testing.T) {
		if dockerSandboxNetworkMatches(nil, nil, nil) {
			t.Fatal("nil container matched")
		}
	})

	t.Run("added host mismatches", func(t *testing.T) {
		if dockerSandboxNetworkMatches(base, []string{"llm.example:10.0.0.20"}, nil) {
			t.Fatal("missing host reported as matching")
		}
	})

	t.Run("changed host mismatches", func(t *testing.T) {
		container := &dockerWorkspaceInspection{extraHosts: []string{dockerSandboxDefaultExtraHost, "llm.example:10.0.0.21"}}
		if dockerSandboxNetworkMatches(container, []string{"llm.example:10.0.0.20"}, nil) {
			t.Fatal("changed host reported as matching")
		}
	})

	t.Run("removed host mismatches", func(t *testing.T) {
		container := &dockerWorkspaceInspection{extraHosts: []string{dockerSandboxDefaultExtraHost, "llm.example:10.0.0.20"}}
		if dockerSandboxNetworkMatches(container, nil, nil) {
			t.Fatal("removed host reported as matching")
		}
	})

	t.Run("dns mismatch", func(t *testing.T) {
		container := &dockerWorkspaceInspection{extraHosts: []string{dockerSandboxDefaultExtraHost}, dns: []string{"10.0.0.53"}}
		if dockerSandboxNetworkMatches(container, nil, []string{"10.0.0.54"}) {
			t.Fatal("changed dns reported as matching")
		}
		if dockerSandboxNetworkMatches(container, nil, nil) {
			t.Fatal("removed dns reported as matching")
		}
	})

	t.Run("matching config", func(t *testing.T) {
		container := &dockerWorkspaceInspection{
			extraHosts: []string{dockerSandboxDefaultExtraHost, "LLM.Example:10.0.0.20"},
			dns:        []string{"10.0.0.53"},
		}
		if !dockerSandboxNetworkMatches(container, []string{"llm.example:10.0.0.20"}, []string{"10.0.0.53"}) {
			t.Fatal("matching config reported as mismatch")
		}
	})

	t.Run("reordered extra hosts match", func(t *testing.T) {
		container := &dockerWorkspaceInspection{
			extraHosts: []string{dockerSandboxDefaultExtraHost, "b.example:10.0.0.2", "a.example:10.0.0.1"},
		}
		if !dockerSandboxNetworkMatches(container, []string{"a.example:10.0.0.1", "b.example:10.0.0.2"}, nil) {
			t.Fatal("reordered extra hosts should match")
		}
	})

	t.Run("without default host gateway checks default entry", func(t *testing.T) {
		if dockerSandboxNetworkMatchesWithDefault(base, nil, nil, false) {
			t.Fatal("container with default host-gateway must mismatch empty config when default gateway is absent")
		}
		if !dockerSandboxNetworkMatchesWithDefault(base, []string{dockerSandboxDefaultExtraHost}, nil, false) {
			t.Fatal("container with default host-gateway should match explicit default config")
		}
	})

	t.Run("with default host gateway checks default entry", func(t *testing.T) {
		if dockerSandboxNetworkMatchesWithDefault(&dockerWorkspaceInspection{}, nil, nil, true) {
			t.Fatal("container without default host-gateway must mismatch empty config when default gateway is required")
		}
		if !dockerSandboxNetworkMatchesWithDefault(base, nil, nil, true) {
			t.Fatal("container with default host-gateway should match empty config when default gateway is required")
		}
	})
}
