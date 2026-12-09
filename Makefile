# Urubu do Pix: atalhos de desenvolvimento.
# Funciona no Git Bash do Windows e em Linux/macOS. Rode `make help`.

.DEFAULT_GOAL := help

COMPOSE ?= docker compose

# No Git Bash o MSYS reescreve argumentos que parecem caminhos Unix (/app/auditor
# vira C:/Program Files/Git/app/auditor) antes de entregá-los ao docker.exe.
# Desligar a conversão não afeta Linux nem macOS.
export MSYS_NO_PATHCONV := 1

# Serviço opcional para `make logs S=psp-a`.
S ?=

# Portas de host: as mesmas do compose.yaml, lidas do .env se ele existir
# (cp .env.example .env). Viram as URLs que os testes e2e e de caos usam.
-include .env
GATEWAY_PORTA ?= 8080
KEYCLOAK_PORTA ?= 8180
REDPANDA_PORTA ?= 19092
TOXIPROXY_PORTA ?= 8474
PSP_A_API_PORTA ?= 18441
PSP_B_API_PORTA ?= 18442
PSP_C_API_PORTA ?= 18443
SPI_API_PORTA ?= 18444
DICT_API_PORTA ?= 18445
ANTIFRAUDE_API_PORTA ?= 18446
AUDITOR_API_PORTA ?= 18447
PSP_A_OPS_PORTA ?= 9101
PSP_B_OPS_PORTA ?= 9102
PSP_C_OPS_PORTA ?= 9103
SPI_OPS_PORTA ?= 9104
DICT_OPS_PORTA ?= 9105
ANTIFRAUDE_OPS_PORTA ?= 9106
AUDITOR_OPS_PORTA ?= 9107

# Só os alvos e2e e chaos recebem estas variáveis: exportá-las para todos
# mudaria os padrões que os testes unitários do testkit conferem.
AMBIENTE_TESTES = 	GATEWAY_URL=http://localhost:$(GATEWAY_PORTA) 	KEYCLOAK_URL=http://localhost:$(KEYCLOAK_PORTA) 	KAFKA_BROKERS=localhost:$(REDPANDA_PORTA) 	TOXIPROXY_URL=http://localhost:$(TOXIPROXY_PORTA) 	PSP_A_API_URL=https://localhost:$(PSP_A_API_PORTA) 	PSP_B_API_URL=https://localhost:$(PSP_B_API_PORTA) 	PSP_C_API_URL=https://localhost:$(PSP_C_API_PORTA) 	SPI_API_URL=https://localhost:$(SPI_API_PORTA) 	DICT_API_URL=https://localhost:$(DICT_API_PORTA) 	ANTIFRAUDE_API_URL=https://localhost:$(ANTIFRAUDE_API_PORTA) 	AUDITOR_API_URL=https://localhost:$(AUDITOR_API_PORTA) 	PSP_A_OPS_URL=http://localhost:$(PSP_A_OPS_PORTA) 	PSP_B_OPS_URL=http://localhost:$(PSP_B_OPS_PORTA) 	PSP_C_OPS_URL=http://localhost:$(PSP_C_OPS_PORTA) 	SPI_OPS_URL=http://localhost:$(SPI_OPS_PORTA) 	DICT_OPS_URL=http://localhost:$(DICT_OPS_PORTA) 	ANTIFRAUDE_OPS_URL=http://localhost:$(ANTIFRAUDE_OPS_PORTA) 	AUDITOR_OPS_URL=http://localhost:$(AUDITOR_OPS_PORTA)

.PHONY: help certs build test test-integration lint up down clean ps logs fumaca e2e chaos load audit

help: ## Lista os alvos disponíveis
	@echo "Alvos do Urubu do Pix:"
	@awk 'BEGIN { FS = ":.*## " } /^##@/ { printf "\n%s\n", substr($$0, 5) } /^[a-zA-Z0-9_-]+:.*## / { printf "  %-18s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

##@ Código

certs: ## Gera a CA e os certificados mTLS em deploy/certs (para testes no host)
	go run ./cmd/certgen

build: ## Compila todos os pacotes
	go build ./...

test: ## Testes unitários com detector de corrida
	go test -race ./...

test-integration: ## Testes de integração (precisam de Docker: Testcontainers)
	go test -race -tags integration -count=1 ./...

lint: ## Análise estática (go vet), inclusive nos testes com build tags
	go vet ./...
	go vet -tags "integration e2e chaos" ./...

##@ Ambiente (Docker Compose)

up: ## Sobe o ambiente inteiro e espera todos ficarem saudáveis
	$(COMPOSE) up -d --build --wait

down: ## Derruba o ambiente (mantém volumes e certificados)
	$(COMPOSE) down

clean: ## Derruba tudo, apaga volumes e os certificados em deploy/certs
	$(COMPOSE) --profile '*' down -v --remove-orphans
	rm -rf deploy/certs

ps: ## Estado dos contêineres
	$(COMPOSE) ps

logs: ## Segue os logs (todos, ou um serviço: make logs S=psp-a)
	$(COMPOSE) logs -f --tail=100 $(S)

##@ Verificação (precisam do ambiente no ar)

fumaca: ## Teste de fumaça: borda, redes, endurecimento, tópicos e auditor
	GATEWAY_PORTA=$(GATEWAY_PORTA) KEYCLOAK_PORTA=$(KEYCLOAK_PORTA) bash scripts/fumaca.sh

e2e: ## Testes ponta a ponta contra o ambiente
	$(AMBIENTE_TESTES) go test -v -tags e2e -count=1 -timeout 20m ./tests/e2e/...

chaos: ## Testes de caos (derruba serviços, injeta latência com Toxiproxy)
	$(AMBIENTE_TESTES) go test -v -tags chaos -count=1 -p 1 -timeout 40m ./tests/chaos/...

load: ## Teste de carga com k6 (tests/load/pix.js)
	$(COMPOSE) --profile load run --rm k6 run /scripts/pix.js

audit: ## Verifica os invariantes (conservação de saldo, idempotência) no auditor
	$(COMPOSE) exec auditor /app/auditor check --wait=60s
