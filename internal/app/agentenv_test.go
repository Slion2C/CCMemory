package app

import (
	"strings"
	"testing"
)

func TestAgentEnvironmentIsEmptyWithoutAProxy(t *testing.T) {
	values, err := agentEnvironment(Config{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(values) != 0 {
		t.Fatalf("values = %v, want none", values)
	}
}

func TestAgentEnvironmentExpandsProxyAndLoopbackBypass(t *testing.T) {
	values, err := agentEnvironment(Config{AgentProxy: "http://127.0.0.1:7890"})
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	joined := strings.Join(values, "|")
	for _, want := range []string{
		"HTTP_PROXY=http://127.0.0.1:7890",
		"HTTPS_PROXY=http://127.0.0.1:7890",
		"ALL_PROXY=http://127.0.0.1:7890",
		"NO_PROXY=127.0.0.1,localhost,::1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %v", want, values)
		}
	}
}

func TestAgentEnvironmentMergesExtraBypassAndTailnetHost(t *testing.T) {
	values, err := agentEnvironment(Config{
		AgentProxy:      "http://127.0.0.1:7890",
		AgentNoProxy:    "10.0.0.0/8, 127.0.0.1",
		Tailnet:         true,
		TailnetHostname: "agentrepo-embed",
	})
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	joined := strings.Join(values, "|")
	if !strings.Contains(joined, "NO_PROXY=127.0.0.1,localhost,::1,10.0.0.0/8,agentrepo-embed") {
		t.Fatalf("bypass list = %v", values)
	}
}

func TestAgentEnvironmentRejectsUnusableConfiguration(t *testing.T) {
	cases := []Config{
		{AgentNoProxy: "10.0.0.0/8"},
		{AgentProxy: "not-a-url"},
		{AgentProxy: "ftp://127.0.0.1:21"},
		{AgentProxy: "http://user:secret@127.0.0.1:7890"},
		{AgentProxy: "http://127.0.0.1:7890/path"},
		{AgentProxy: "http://127.0.0.1:7890?x=1"},
		{AgentProxy: "http://"},
		{AgentProxy: "http://127.0.0.1:7890", AgentNoProxy: "bad entry"},
	}
	for _, cfg := range cases {
		if _, err := agentEnvironment(cfg); err == nil {
			t.Fatalf("config accepted: %+v", cfg)
		}
	}
}
