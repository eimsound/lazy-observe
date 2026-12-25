package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/eimsound/lazy-observe/internal/ai"
	appconfig "github.com/eimsound/lazy-observe/internal/config"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type agentOptions struct {
	config, platform, tokenFile, name, instance string
	insecure, private                           bool
	hosts                                       []string
	concurrency                                 int
	poll, renew, heartbeat                      time.Duration
}

func newAgentCommand() *cobra.Command {
	var o agentOptions
	cmd := &cobra.Command{Use: "agent", Short: "Run an external Issue AI agent", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.load(cmd); err != nil {
				return err
			}
			return o.run(cmd.Context())
		}}
	f := cmd.Flags()
	defaults := appconfig.Defaults().AI.Agent
	f.StringVar(&o.config, "config", "", "YAML file for ai.agent and outbound settings")
	f.StringVar(&o.platform, "platform-url", "", "Platform URL (required, HTTPS outside loopback)")
	f.StringVar(&o.tokenFile, "token-file", "", "File containing the loa_ agent token (required)")
	f.BoolVar(&o.insecure, "allow-insecure-http", false, "Allow cleartext HTTP to a non-loopback platform")
	f.StringVar(&o.name, "name", "", "Agent display name (defaults to instance ID)")
	f.StringVar(&o.instance, "instance-id", "", "Unique lease owner (random by default)")
	f.IntVar(&o.concurrency, "concurrency", defaults.Concurrency, "Concurrent jobs (1–64)")
	f.DurationVar(&o.poll, "poll-interval", 3*time.Second, "Job polling interval")
	f.DurationVar(
		&o.renew,
		"lease-renew-interval",
		defaults.LeaseRenewInterval.Value(),
		"Maximum lease renewal interval",
	)
	f.DurationVar(&o.heartbeat, "heartbeat-interval", 30*time.Second, "Agent heartbeat interval")
	f.BoolVar(&o.private, "allow-private-outbound", false, "Permit private provider destinations")
	f.StringSliceVar(
		&o.hosts,
		"outbound-allowed-hosts",
		nil,
		"Allowed private provider hosts, host:port pairs or CIDRs",
	)
	return cmd
}

func (o *agentOptions) load(cmd *cobra.Command) error {
	flags := cmd.Flags()
	if o.config != "" {
		var file struct {
			AI       appconfig.AI `yaml:"ai"`
			Outbound struct {
				AllowPrivate bool     `yaml:"allow_private_destinations"`
				AllowedHosts []string `yaml:"allowed_hosts"`
			} `yaml:"outbound"`
		}
		file.AI = appconfig.Defaults().AI
		raw, err := os.ReadFile(o.config)
		if err != nil {
			return err
		}
		if yaml.Unmarshal(raw, &file) != nil {
			return errors.New("invalid agent configuration")
		}
		if !flags.Changed("concurrency") {
			o.concurrency = file.AI.Agent.Concurrency
		}
		if !flags.Changed("lease-renew-interval") {
			o.renew = file.AI.Agent.LeaseRenewInterval.Value()
		}
		if !flags.Changed("allow-private-outbound") {
			o.private = file.Outbound.AllowPrivate
		}
		if !flags.Changed("outbound-allowed-hosts") {
			o.hosts = file.Outbound.AllowedHosts
		}
	}
	for _, key := range []string{
		"platform-url", "token-file", "allow-insecure-http", "name", "instance-id", "concurrency",
		"poll-interval", "lease-renew-interval", "heartbeat-interval", "allow-private-outbound", "outbound-allowed-hosts",
	} {
		if flags.Changed(key) {
			continue
		}
		env := "LO_AI_AGENT_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
		switch key {
		case "allow-private-outbound":
			env = "LO_OUTBOUND_ALLOW_PRIVATE_DESTINATIONS"
		case "outbound-allowed-hosts":
			env = "LO_OUTBOUND_ALLOWED_HOSTS"
		}
		if v, ok := os.LookupEnv(env); ok {
			if err := flags.Set(key, strings.TrimSpace(v)); err != nil {
				return fmt.Errorf("invalid %s", env)
			}
		}
	}
	return nil
}

func (o agentOptions) run(parent context.Context) error {
	if o.tokenFile == "" || o.platform == "" {
		return errors.New("--platform-url and --token-file are required")
	}
	if o.concurrency < 1 || o.concurrency > 64 || o.poll <= 0 || o.heartbeat <= 0 || o.renew <= 0 {
		return errors.New("agent concurrency must be 1–64 and intervals must be positive")
	}
	if o.instance == "" {
		o.instance = "agent-" + rand.Text()
	}
	for _, v := range []string{o.instance, o.name} {
		if len(v) > 255 || strings.TrimSpace(v) != v || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return errors.New("invalid agent name or instance ID")
		}
	}
	policy, err := outbound.ParseAllowlist(o.hosts)
	if err != nil {
		return err
	}
	policy.AllowPrivate = o.private
	token, err := readAgentToken(o.tokenFile)
	if err != nil {
		return err
	}
	port, err := agentapi.NewClient(
		agentapi.ClientConfig{PlatformURL: o.platform, Token: token, AllowInsecureHTTP: o.insecure},
	)
	if err != nil {
		return err
	}
	agent, err := issueai.NewAgent(issueai.AgentConfig{
		Port: port, Executor: ai.NewExecutor(ai.ExecutorConfig{Outbound: policy}),
		InstanceID: o.instance, Name: o.name, Version: Version, Mode: meta.AIAgentModeExternal,
		Concurrency: o.concurrency, LeaseRenewInterval: o.renew, HeartbeatInterval: o.heartbeat,
		FallbackPollInterval: o.poll, Metrics: issueai.NewAgentMetrics(nil),
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	agent.Start(ctx)
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return agent.Close(shutdown)
}

func readAgentToken(path string) (agentapi.WireSecret, error) {
	f, err := os.Open(path)
	if err != nil {
		return agentapi.WireSecret{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) > 4096 {
		return agentapi.WireSecret{}, errors.New("cannot read agent token or file exceeds 4096 bytes")
	}
	token, newline := strings.CutSuffix(string(data), "\n")
	if newline {
		token = strings.TrimSuffix(token, "\r")
	}
	return agentapi.NewWireSecret(token), nil
}
