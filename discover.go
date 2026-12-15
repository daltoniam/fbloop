package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"strings"

	"github.com/daltoniam/fbloop/internal/config"
	"github.com/daltoniam/fbloop/internal/discovery"
)

func cmdDiscover(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	parent := fs.String("context", "", "earlier context, such as the Slack thread parent")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return errors.New("usage: fbloop discover [--context TEXT] QUESTION")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(cfg.DiscoveryRepos) == 0 {
		return errors.New("no discovery_repos configured")
	}
	result := (discovery.Finder{Repos: cfg.DiscoveryRepos}).Find(ctx, discovery.Query{Context: *parent, Question: pos[0]})
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}
