.PHONY: dev run test vet check-ui check build build-linux deploy

HOST ?= root@your-server

dev:
	cd ui && npm run dev

# A UI embutida no binário inclui ui/node_modules/shablon (ver go:embed em
# main.go): sem o npm ci um checkout limpo não compila.
ui/node_modules: ui/package-lock.json
	npm ci --prefix ui
	touch ui/node_modules

run: ui/node_modules
	go run .

test: ui/node_modules
	go test ./...

vet: ui/node_modules
	go vet ./...

check-ui:
	find ui/src ui/scripts \( -name '*.js' -o -name '*.mjs' \) -print0 | xargs -0 -n1 node --check
	node ui/scripts/check-i18n.mjs

check: vet test check-ui

# A versão vai por -ldflags: o Go só embute o commit sozinho num clone comum
# (num git worktree, em que .git é um arquivo, não embute).
build: ui/node_modules
	go build -ldflags "-X main.version=$$(git describe --tags --always --dirty)" -o bin/dokk .

build-linux: ui/node_modules
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-X main.version=$$(git describe --tags --always --dirty)" -o bin/dokk-linux-amd64 .

deploy: build-linux
	scp bin/dokk-linux-amd64 $(HOST):/usr/local/bin/dokk.new
	ssh $(HOST) 'mv /usr/local/bin/dokk.new /usr/local/bin/dokk && systemctl restart dokk'
