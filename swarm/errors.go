package swarm

import (
	"errors"
	"fmt"
	"strings"
)

// Erros escritos pelo próprio dokk. Ficam tipados e em texto técnico neutro
// para o pacote main traduzir pelo catálogo antes de mostrar ao usuário.

// ConfigSetError: atualizar variáveis falhou. O stderr é descartado de
// propósito porque repete os argumentos, que carregam o valor do secret.
type ConfigSetError struct {
	Keys []string
}

func (e *ConfigSetError) Error() string {
	return "config set " + strings.Join(e.Keys, " ") + " failed"
}

// ConfigStoredError: a app já estava caída antes da mudança de variável; o
// valor ficou gravado e ela continua caída (Message é o erro da task).
type ConfigStoredError struct {
	Keys    []string
	Message string
}

func (e *ConfigStoredError) Error() string {
	return "config " + strings.Join(e.Keys, " ") + " stored; the app was already down and is still down: " + e.Message
}

// DomainInUseError: o domínio já é de outro ambiente.
type DomainInUseError struct{ Domain, App, Env string }

func (e *DomainInUseError) Error() string {
	return "domain " + e.Domain + " is already used by " + e.App + "/" + e.Env
}

// RegistryStatusError: a API do registry respondeu com status diferente de 200.
type RegistryStatusError struct {
	Status string
}

func (e *RegistryStatusError) Error() string { return "registry: HTTP " + e.Status }

// RegistryLoginError: docker login falhou; Stderr já vem sem a senha.
type RegistryLoginError struct {
	Server, Stderr string
}

func (e *RegistryLoginError) Error() string {
	return "docker login " + e.Server + ": " + e.Stderr
}

// DockerConfigError: o config.json do docker não pôde ser lido.
type DockerConfigError struct {
	Err error
}

func (e *DockerConfigError) Error() string { return "docker config.json: " + e.Err.Error() }
func (e *DockerConfigError) Unwrap() error { return e.Err }

// ErrNoVersion: `docker version` rodou mas não devolveu uma versão.
var ErrNoVersion = errors.New("docker version: no output")

// EnvNotFoundError: o ambiente pedido não existe; Available lista os que a
// app tem (vazio = a app não existe).
type EnvNotFoundError struct {
	App, Env  string
	Available []string
}

func (e *EnvNotFoundError) Error() string {
	return "env " + e.Env + " not found in app " + e.App + " (available: " + strings.Join(e.Available, ", ") + ")"
}

// EnvExistsError: o ambiente já existe.
type EnvExistsError struct{ App, Env string }

func (e *EnvExistsError) Error() string { return "env " + e.Env + " already exists in app " + e.App }

// DeployRolledBackError: o Swarm reverteu o update (task caiu ou o
// HEALTHCHECK falhou) ou o dokk voltou a spec anterior (Client.revert).
// Port > 0: a causa foi a porta que nunca abriu (Client.probe); DefaultPort:
// era a porta padrão (domínio sem porta configurada).
type DeployRolledBackError struct {
	Service, Message string
	Port             int
	DefaultPort      bool
	Ref              Ref // para a mensagem dizer o comando exato
}

func (e *DeployRolledBackError) Error() string {
	return "deploy of " + e.Service + " rolled back: " + e.Message
}

// InvalidProbeWindowError: prazo da porta fora de 5s..300s (segundos inteiros).
type InvalidProbeWindowError struct{ Value string }

func (e *InvalidProbeWindowError) Error() string {
	return fmt.Sprintf("invalid port timeout %q: use whole seconds from 5s to 300s", e.Value)
}

// PortClosedError: a porta pedida não está aberta na app no ar; nada mudou.
type PortClosedError struct {
	Service string
	Port    int
}

func (e *PortClosedError) Error() string {
	return fmt.Sprintf("port %d is not open in %s; the port was not changed", e.Port, e.Service)
}

// DeployFailedError: as tasks não subiram (sem versão anterior para voltar).
type DeployFailedError struct {
	Service, Message string
	Port             int
	DefaultPort      bool
	Ref              Ref
}

func (e *DeployFailedError) Error() string { return "deploy of " + e.Service + " failed: " + e.Message }

// CaddyConfigError: `caddy validate` recusou o Caddyfile gerado; o anterior
// continua valendo.
type CaddyConfigError struct{ Output string }

func (e *CaddyConfigError) Error() string { return "caddy rejected the config: " + e.Output }

// NetworkInUseError: a rede ainda tem apps conectadas.
type NetworkInUseError struct {
	Network string
	Apps    []string
}

func (e *NetworkInUseError) Error() string {
	return "network " + e.Network + " is in use by " + strings.Join(e.Apps, ", ")
}

// NetworkExistsError: já existe uma rede com esse nome.
type NetworkExistsError struct{ Network string }

func (e *NetworkExistsError) Error() string { return "network " + e.Network + " already exists" }

// NetworkNotFoundError: a rede não existe ou não é do dokk.
type NetworkNotFoundError struct{ Network string }

func (e *NetworkNotFoundError) Error() string { return "network " + e.Network + " not found" }

// InvalidNameError: nome de app, ambiente ou rede fora da regra.
type InvalidNameError struct{ Kind, Name string }

func (e *InvalidNameError) Error() string { return "invalid " + e.Kind + " name: " + e.Name }

// CertError: o par cert/chave foi recusado. Reason é "mismatch",
// "not-covering", "expired", "not-yet-valid", "parse" ou "domains-not-covered" (os domínios
// novos do ambiente não cabem no cert próprio já instalado).
type CertError struct{ Reason, Detail string }

func (e *CertError) Error() string { return "certificate " + e.Reason + ": " + e.Detail }

// VersionNotFoundError: o histórico do ambiente não tem um deploy com esse id.
type VersionNotFoundError struct{ App, Env, ID string }

func (e *VersionNotFoundError) Error() string {
	return "version " + e.ID + " not found in " + e.App + "/" + e.Env
}
