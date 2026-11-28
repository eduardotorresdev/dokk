package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

// Version devolve a versão do Docker Engine. Erro = Docker ausente ou parado.
func (c *Client) Version(ctx context.Context) (string, error) {
	out, err := c.Runner.Run(ctx, "docker", "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(out)
	if v == "" {
		return "", ErrNoVersion
	}
	return v, nil
}

// SwarmActive diz se o Docker já está em modo Swarm.
func (c *Client) SwarmActive(ctx context.Context) bool {
	out, err := c.Runner.Run(ctx, "docker", "info", "--format", "{{.Swarm.LocalNodeState}}")
	return err == nil && strings.TrimSpace(out) == "active"
}

// InitSwarm liga o modo Swarm (nó único) se ainda não estiver.
func (c *Client) InitSwarm(ctx context.Context) error {
	if c.SwarmActive(ctx) {
		return nil
	}
	_, err := c.Runner.Run(ctx, "docker", "swarm", "init", "--advertise-addr", "127.0.0.1")
	return err
}

// HostInfo diz se dá para instalar o Docker/Swarm nesta máquina.
type HostInfo struct {
	OS        string `json:"os"`
	OSVersion string `json:"os-version"`
	// OSLike é o ID_LIKE do os-release (família da distro).
	OSLike     string `json:"-"`
	Arch       string `json:"arch"`
	Root       bool   `json:"root"`
	CanInstall bool   `json:"can-install"`
	Reason     string `json:"reason,omitempty"`
	// ReasonCode ("os", "arch", "root") e ReasonArg deixam a UI e a API
	// traduzirem o motivo; Reason fica em pt-BR.
	ReasonCode string `json:"reason-code,omitempty"`
	ReasonArg  string `json:"reason-arg,omitempty"`
}

// Host lê o sistema.
func Host() HostInfo {
	osRelease := ""
	if runtime.GOOS == "linux" {
		b, _ := os.ReadFile("/etc/os-release")
		osRelease = string(b)
	}
	return hostInfo(runtime.GOOS, runtime.GOARCH, osRelease, os.Geteuid())
}

func hostInfo(goos, arch, osRelease string, euid int) HostInfo {
	h := HostInfo{OS: goos, Arch: arch, Root: euid == 0}
	for _, l := range strings.Split(osRelease, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			h.OS = v
		case "VERSION_ID":
			h.OSVersion = v
		case "ID_LIKE":
			h.OSLike = v
		}
	}
	switch {
	case goos != "linux":
		h.Reason, h.ReasonCode, h.ReasonArg = fmt.Sprintf("O dokk só instala o Docker em Linux (%s).", goos), "os", goos
	case arch != "amd64" && arch != "arm64":
		h.Reason, h.ReasonCode, h.ReasonArg = fmt.Sprintf("Arquitetura não suportada (%s).", arch), "arch", arch
	case euid != 0:
		h.Reason, h.ReasonCode = "O dokk precisa rodar como root para instalar o Docker.", "root"
	default:
		h.CanInstall = true
	}
	return h
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// runLines roda o comando com env extra e manda cada linha (stdout+stderr,
// sem ANSI) para line.
func runLines(ctx context.Context, env []string, line func(string), name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	// Grupo próprio para matar apt, docker e cia. junto se o contexto acabar.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	readLines(out, line)
	return cmd.Wait()
}

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`)

func ValidDomain(d string) bool { return len(d) <= 253 && domainRe.MatchString(d) }

var emailRe = regexp.MustCompile(`^[^@\s{}"]+@[^@\s{}"]+\.[^@\s{}"]+$`)

// ValidEmail: o e-mail vai para o Caddyfile, então nada de chaves, aspas ou espaço.
func ValidEmail(e string) bool { return len(e) <= 254 && emailRe.MatchString(e) }

// Settings são as configurações globais do dokk (<data>/settings.json).
type Settings struct {
	Domain    string `json:"domain,omitempty"`
	AcmeEmail string `json:"acme-email,omitempty"`
}

func (c *Client) settingsPath() string { return filepath.Join(c.DataDir, "settings.json") }

func (c *Client) Settings() Settings {
	var s Settings
	if b, err := os.ReadFile(c.settingsPath()); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

// SaveSettings valida, grava e regenera o Caddyfile (o e-mail do ACME fica
// no bloco global). Se o proxy não sincronizar (Swarm inativo, Caddy
// recusou), as configurações anteriores voltam.
func (c *Client) SaveSettings(ctx context.Context, s Settings) error {
	if s.Domain != "" && !ValidDomain(s.Domain) {
		return fmt.Errorf("domínio inválido: %q", s.Domain)
	}
	if s.AcmeEmail != "" && !ValidEmail(s.AcmeEmail) {
		return fmt.Errorf("e-mail inválido: %q", s.AcmeEmail)
	}
	old, oldErr := os.ReadFile(c.settingsPath())
	if err := writeJSON(c.settingsPath(), s); err != nil {
		return err
	}
	if err := c.SyncProxy(ctx); err != nil {
		if oldErr == nil {
			writeFile(c.settingsPath(), old)
		} else {
			os.Remove(c.settingsPath())
		}
		return err
	}
	return nil
}

// GlobalDomains: o domínio global como lista (formato antigo da API).
func (c *Client) GlobalDomains() []string {
	if d := c.Settings().Domain; d != "" {
		return []string{d}
	}
	return []string{}
}

// writeJSON grava atômico (tmp 0600 + rename).
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

func writeFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
