package swarm

// Garante o Docker pelo gerenciador de pacotes da distro (ou get.docker.com).

import (
	"context"
	"strings"
)

// dockerPkgScript devolve o trecho de shell que instala o Docker na distro
// (ID e ID_LIKE do os-release). Distros que o get.docker.com conhece usam
// o script oficial; as outras, o pacote da própria distro.
func dockerPkgScript(id, like string) string {
	fam := " " + id + " " + like + " "
	has := func(names ...string) bool {
		for _, n := range names {
			if strings.Contains(fam, " "+n+" ") {
				return true
			}
		}
		return false
	}
	switch {
	case id == "ubuntu" || id == "debian" || id == "raspbian" || id == "centos" || id == "fedora" || id == "rhel":
		return getDockerScript
	case id == "amzn":
		return "if command -v dnf >/dev/null 2>&1; then dnf -y install docker; else yum -y install docker; fi"
	case has("rhel", "centos", "fedora"):
		// Rocky, Alma, Oracle e afins: repositório do docker-ce para CentOS.
		// O config-manager do dnf5 mudou de sintaxe; tenta as duas.
		return "dnf -y install dnf-plugins-core\n" +
			"dnf config-manager --add-repo https://download.docker.com/linux/centos/docker-ce.repo || dnf config-manager addrepo --from-repofile=https://download.docker.com/linux/centos/docker-ce.repo\n" +
			"dnf -y install docker-ce docker-ce-cli containerd.io"
	case has("arch", "archarm", "manjaro"):
		return "pacman -Sy --noconfirm --needed docker"
	case has("suse", "opensuse", "sles") || strings.HasPrefix(id, "opensuse"):
		return "zypper --non-interactive install docker"
	case id == "alpine":
		return "apk add --no-cache docker"
	case has("debian", "ubuntu"):
		return "apt-get update\nDEBIAN_FRONTEND=noninteractive apt-get install -y docker.io"
	}
	return getDockerScript
}

const getDockerScript = `if command -v curl >/dev/null 2>&1; then curl -fsSL https://get.docker.com -o /tmp/get-docker.sh; else wget -qO /tmp/get-docker.sh https://get.docker.com; fi
sh /tmp/get-docker.sh
rm -f /tmp/get-docker.sh`

// dockerScript instala o Docker se faltar, liga o serviço (systemd ou
// OpenRC) e espera o daemon responder.
func dockerScript(id, like string) string {
	return `set -e
if command -v docker >/dev/null 2>&1; then
  echo "Docker found: $(docker --version)"
else
` + indent(dockerPkgScript(id, like)) + `
fi
if docker info >/dev/null 2>&1; then exit 0; fi
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  systemctl enable --now docker
elif command -v rc-update >/dev/null 2>&1; then
  rc-update add docker default
  rc-service docker start
else
  service docker start
fi
i=0
until docker info >/dev/null 2>&1; do
  i=$((i + 1))
  if [ "$i" -gt 60 ]; then echo "Docker did not start" >&2; exit 1; fi
  sleep 1
done
echo "Docker is running: $(docker --version)"
`
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(s, "\n", "\n  ")
}

// EnsureDocker instala e liga o Docker (h vem do Host), mandando o log para line.
func EnsureDocker(ctx context.Context, h HostInfo, line func(string)) error {
	return runLines(ctx, nil, line, "sh", "-c", dockerScript(h.OS, h.OSLike))
}

