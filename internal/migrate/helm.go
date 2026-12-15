// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// helmCLI runs the helm binary against the cluster the migration was given.
type helmCLI struct {
	bin        string
	kubeconfig string
	context    string
	timeout    time.Duration
}

func (m *Migrator) helm() helmCLI {
	bin := m.opts.Helm
	if bin == "" {
		bin = "helm"
	}
	return helmCLI{bin: bin, kubeconfig: m.opts.Kubeconfig, context: m.opts.Context, timeout: m.opts.Timeout}
}

// command is the full command line of a helm call, as it runs.
func (h helmCLI) command(args ...string) []string {
	out := append([]string{h.bin}, args...)
	if h.kubeconfig != "" {
		out = append(out, "--kubeconfig", h.kubeconfig)
	}
	if h.context != "" {
		out = append(out, "--kube-context", h.context)
	}
	return out
}

func (h helmCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	line := h.command(args...)
	args = line[1:]
	cmd := exec.CommandContext(ctx, h.bin, args...) //nolint:gosec // the helm binary and its arguments come from the operator
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("helm %s: %w: %s", strings.Join(args[:min(len(args), 3)], " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// helmRelease is a deployed release of a namespace.
type helmRelease struct {
	Name       string    `json:"name"`
	Namespace  string    `json:"namespace"`
	Chart      string    `json:"chart"`
	Version    string    `json:"version"`
	DeployedAt time.Time `json:"deployedAt"`
}

func (h helmCLI) releases(ctx context.Context, namespace string) ([]helmRelease, error) {
	out, err := h.run(ctx, "list", "--namespace", namespace, "--output", "json")
	if err != nil {
		return nil, err
	}
	var listed []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(out, &listed); err != nil {
		return nil, fmt.Errorf("helm list: %w", err)
	}
	releases := make([]helmRelease, 0, len(listed))
	for _, l := range listed {
		out, err := h.run(ctx, "get", "metadata", l.Name, "--namespace", namespace, "--output", "json")
		if err != nil {
			return nil, err
		}
		var md struct {
			Chart      string `json:"chart"`
			Version    string `json:"version"`
			DeployedAt string `json:"deployedAt"`
		}
		if err := json.Unmarshal(out, &md); err != nil {
			return nil, fmt.Errorf("helm get metadata %s: %w", l.Name, err)
		}
		deployed, _ := time.Parse(time.RFC3339, md.DeployedAt)
		releases = append(releases, helmRelease{
			Name: l.Name, Namespace: namespace, Chart: md.Chart, Version: md.Version, DeployedAt: deployed,
		})
	}
	sort.SliceStable(releases, func(i, j int) bool { return releases[i].DeployedAt.Before(releases[j].DeployedAt) })
	return releases, nil
}

// values returns the values the operator set on a release, or with all, every value it was
// rendered with, chart defaults included.
func (h helmCLI) values(ctx context.Context, r helmRelease, all bool) (map[string]any, error) {
	args := []string{"get", "values", r.Name, "--namespace", r.Namespace, "--output", "json"}
	if all {
		args = append(args, "--all")
	}
	out, err := h.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var values map[string]any
	if err := json.Unmarshal(out, &values); err != nil {
		return nil, fmt.Errorf("helm get values %s: %w", r.Name, err)
	}
	if values == nil {
		values = map[string]any{}
	}
	return values, nil
}

// uninstallArgs removes a release without running its hooks: the migration replaces what it
// removes.
func (h helmCLI) uninstallArgs(r helmRelease) []string {
	return []string{"uninstall", r.Name, "--namespace", r.Namespace, "--no-hooks", "--wait", "--timeout", h.timeout.String()}
}

func (h helmCLI) uninstall(ctx context.Context, r helmRelease) error {
	_, err := h.run(ctx, h.uninstallArgs(r)...)
	return err
}
