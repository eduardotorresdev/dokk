package swarm

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ExecMaxOutput limita a saída guardada de um comando (stdout+stderr).
const ExecMaxOutput = 1 << 20

// capWriter guarda até max bytes e descarta o resto, marcando o corte.
type capWriter struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
			w.truncated = true
		} else {
			w.buf.Write(p)
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

// ExecResult é a saída combinada e o código de saída do comando.
type ExecResult struct {
	Output    string
	ExitCode  int
	Truncated bool
}

// Exec roda o comando sem TTY, com a saída limitada a ExecMaxOutput:
// "enter" faz docker exec no container de uma task rodando; "run" sobe um
// container descartável (docker run --rm) com a mesma imagem, variáveis,
// volumes e redes. Código de saída diferente de zero não é erro: volta em
// ExitCode.
func (c *Client) Exec(ctx context.Context, mode string, r Ref, process string, cmd []string) (ExecResult, error) {
	if len(cmd) == 0 {
		return ExecResult{}, errors.New("comando vazio")
	}
	if mode == "run" {
		s, err := c.get(ctx, r)
		if err != nil {
			return ExecResult{}, err
		}
		if s.Spec.Labels[LabelImage] == "" {
			return ExecResult{}, &DeployFailedError{Service: r.Service(), Message: "not deployed"}
		}
		nets, err := c.networkNames(ctx)
		if err != nil {
			return ExecResult{}, err
		}
		args, env := runArgs(specOf(s, nets), cmd)
		return runCapped(ctx, env, "docker", args)
	}
	out, err := c.Runner.Run(ctx, "docker", "ps", "-q", "--filter", "label=com.docker.swarm.service.name="+r.Service(), "--filter", "status=running")
	if err != nil {
		return ExecResult{}, err
	}
	id, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if id == "" {
		if _, err := c.get(ctx, r); err != nil {
			return ExecResult{}, err
		}
		return ExecResult{}, &DeployFailedError{Service: r.Service(), Message: "no running task"}
	}
	return runCapped(ctx, nil, "docker", append([]string{"exec", id}, cmd...))
}

// runArgs monta o docker run de um comando avulso. As variáveis vão pelo
// ambiente do processo docker (-e NOME sem valor), fora do argv que o ps mostra.
func runArgs(sp Spec, cmd []string) (args, env []string) {
	args = []string{"run", "--rm", "--network", sp.Ref.Network(), "--label", LabelApp + "=" + sp.Ref.App, "--label", LabelEnv + "=" + sp.Ref.Env}
	for _, n := range sp.Networks {
		args = append(args, "--network", n)
	}
	for _, k := range sortedKeys(sp.Env) {
		args = append(args, "-e", k)
		env = append(env, k+"="+sp.Env[k])
	}
	for _, m := range sp.Mounts {
		args = append(args, "--mount", mountArg(m))
	}
	return append(append(args, sp.Image), cmd...), env
}

func runCapped(ctx context.Context, env []string, name string, args []string) (ExecResult, error) {
	c := exec.CommandContext(ctx, name, args...)
	if env != nil {
		c.Env = append(os.Environ(), env...)
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	out := &capWriter{max: ExecMaxOutput}
	c.Stdout, c.Stderr = out, out
	err := c.Run()
	res := ExecResult{Output: StripANSI(out.buf.String()), Truncated: out.truncated}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, err
}

// Logs devolve as últimas n linhas do log do ambiente, sem acompanhar.
func (c *Client) Logs(ctx context.Context, r Ref, n int) ([]string, error) {
	if _, err := c.get(ctx, r); err != nil {
		return nil, err
	}
	// runCapped junta stdout e stderr (o service logs repassa os dois).
	res, err := runCapped(ctx, nil, "docker", []string{"service", "logs", "--raw", "--timestamps", "--no-trunc", "--tail", strconv.Itoa(n), r.Service()})
	if err != nil {
		return nil, err
	}
	return lastLines(res.Output, n), nil
}

// lastLines ordena pelo timestamp (o service logs junta as tasks fora de
// ordem e aplica o --tail a cada uma), fica com as n últimas e tira o
// timestamp.
func lastLines(out string, n int) []string {
	lines := []string{}
	for _, l := range strings.Split(out, "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	sort.SliceStable(lines, func(i, j int) bool { return logTime(lines[i]) < logTime(lines[j]) })
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		if _, text, ok := strings.Cut(l, " "); ok && logTime(l) != "" {
			lines[i] = text
		}
	}
	return lines
}

// logTime: o RFC3339Nano do começo da linha (largura fixa, ordena como
// texto); "" se a linha não começa com um.
func logTime(l string) string {
	ts, _, _ := strings.Cut(l, " ")
	if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
		return ""
	}
	return ts
}
