package swarm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"strings"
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
	id := randomID()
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
		// Nome próprio: se o exec for cancelado, o container é removido (o
		// docker run, sozinho, o deixaria rodando até o comando acabar).
		name := "dokk-exec-" + id
		args = append([]string{"run", "--name", name}, args[1:]...)
		res, err := runCapped(ctx, env, "docker", args)
		if ctx.Err() != nil {
			c.Runner.Run(context.WithoutCancel(ctx), "docker", "rm", "-f", name)
		}
		return res, err
	}
	out, err := c.Runner.Run(ctx, "docker", "ps", "-q", "--filter", "label=com.docker.swarm.service.name="+r.Service(), "--filter", "status=running")
	if err != nil {
		return ExecResult{}, err
	}
	cid, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	marker := id
	if cid == "" {
		if _, err := c.get(ctx, r); err != nil {
			return ExecResult{}, err
		}
		return ExecResult{}, &DeployFailedError{Service: r.Service(), Message: "no running task"}
	}
	res, err := runCapped(ctx, nil, "docker", append([]string{"exec", "-e", "DOKK_EXEC=" + marker, cid}, cmd...))
	if ctx.Err() != nil {
		killMarked(marker)
	}
	return res, err
}

func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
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
	ownGroup(c)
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
