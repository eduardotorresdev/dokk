// Package swarm conversa com o Docker Swarm do servidor executando a CLI do
// docker e converte as saídas em structs.
package swarm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Runner executa um comando (docker) e devolve o stdout.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// LocalRunner executa os binários na própria máquina.
type LocalRunner struct{}

func (LocalRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// InputRunner é um Runner que também manda dados pelo stdin (senhas e
// chaves não vão para a linha de comando, onde aparecem no ps).
type InputRunner interface {
	RunInput(ctx context.Context, stdin, name string, args ...string) (string, error)
}

func (LocalRunner) RunInput(ctx context.Context, stdin, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

var errRunnerNoStdin = errors.New("runner sem suporte a stdin")

// runInput falha se o Runner não aceitar stdin.
func (c *Client) runInput(ctx context.Context, stdin, name string, args ...string) (string, error) {
	r, ok := c.Runner.(InputRunner)
	if !ok {
		return "", errRunnerNoStdin
	}
	return r.RunInput(ctx, stdin, name, args...)
}
