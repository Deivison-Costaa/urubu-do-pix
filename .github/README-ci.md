# CI e DevSecOps

Pipeline único em `.github/workflows/ci.yml` (ADR-0004). Roda em todo push e PR na `main` e também manualmente (`workflow_dispatch`). As versões das ferramentas ficam no bloco `env` do próprio arquivo, num lugar só. As actions e a imagem base são atualizadas pelo Dependabot (`.github/dependabot.yml`).

## Jobs

```
go ──┬─> imagem ───┐
     └─> ambiente ─┤
lint ──────────────┼─> publicar (só push na main do repositório oficial)
seguranca ─────────┘
```

| Job | O que faz |
|---|---|
| `go` | `gofmt -l`, `go mod tidy -diff`, `go vet` (também com as tags `integration e2e chaos canary`), testes unitários com `-race` e cobertura (artefato `cobertura`), testes de integração (`-tags integration`, Testcontainers no Docker do runner) |
| `lint` | golangci-lint com o `.golangci.yml`, que inclui o gosec e as build tags |
| `seguranca` | govulncheck (falha só em vulnerabilidade alcançável pelo código) e Trivy no repositório: dependências, segredos e configuração (Dockerfile e manifestos do Kubernetes), com os achados aceitos em `.trivyignore.yaml` |
| `imagem` | build da imagem única (`deploy/docker/Dockerfile`, todos os binários de `cmd/*`), Trivy na imagem e SBOM SPDX (artefato `sbom.spdx.json`) |
| `ambiente` | `docker compose up --build --wait` com o `.env.example`, `scripts/fumaca.sh` (borda, redes segmentadas, endurecimento, tópicos e auditor) e `make e2e`; logs em caso de falha e `docker compose down -v` sempre |
| `publicar` | só em push na `main` de `Deivison-Costaa/urubu-do-pix`, depois de todos os outros: envia a imagem ao GHCR com SBOM e proveniência SLSA (`provenance: mode=max`) e assina o digest com Cosign keyless |

Os scanners falham em achado HIGH ou CRITICAL que já tenha correção (`--ignore-unfixed`).

Decisões:
- **Actions fixadas por SHA de commit**, com a versão no comentário. Uma tag reapontada não muda o código executado.
- **Permissões mínimas:** `contents: read` no workflow inteiro. Só o `publicar` recebe `packages: write` (GHCR) e `id-token: write` (OIDC do Cosign).
- **Cancelamento:** em PR, um push novo cancela a execução anterior. Na `main`, não, porque parar uma publicação no meio deixaria a imagem sem assinatura.
- **Publicação só no repositório oficial:** forks e o repositório de preparação rodam tudo, menos o `publicar`.
- **Trivy pela imagem oficial** (`aquasec/trivy`), e não pela action, para ler o `.trivyignore.yaml`.
- **Sem SARIF no code scanning:** o envio exige o GitHub Advanced Security em repositório privado. Os achados aparecem no log do job, que falha.

## Rodar os mesmos checks localmente

As versões são as do `ci.yml`. No Git Bash, prefixe os `docker run` com `MSYS_NO_PATHCONV=1` e troque `$PWD` por `$(pwd -W)`.

```bash
# job go
gofmt -l .                                   # saída vazia = ok
go mod tidy -diff
go vet ./... && go vet -tags "integration e2e chaos canary" ./...
go test -race -count=1 ./...
go test -race -count=1 -tags integration -timeout 20m ./...   # precisa do Docker

# job lint
docker run --rm -v "$PWD:/app" -w /app golangci/golangci-lint:v2.15.0 golangci-lint run

# job seguranca (num clone limpo: o Trivy acusaria as chaves de deploy/certs)
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
docker run --rm -v "$PWD:/src" -w /src aquasec/trivy:0.75.0 fs \
  --scanners vuln,secret,misconfig --severity HIGH,CRITICAL --ignore-unfixed \
  --ignorefile .trivyignore.yaml --exit-code 1 .

# job imagem
docker build -f deploy/docker/Dockerfile -t urubu-do-pix:ci .
docker run --rm -v /var/run/docker.sock:/var/run/docker.sock aquasec/trivy:0.75.0 image \
  --image-src docker --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 urubu-do-pix:ci

# job ambiente
make up && make fumaca && make e2e && make down

# validar o workflow
docker run --rm -v "$PWD:/repo" -w /repo rhysd/actionlint:latest
```

## Cosign keyless

- **Sem segredos.** Não há chave privada nem `COSIGN_PASSWORD`. O `cosign sign` troca o token OIDC do job (`id-token: write`) por um certificado de curta duração (Fulcio) e registra a assinatura no log público Rekor.
- **Identidade da assinatura:** o workflow `ci.yml` na branch `main` do repositório oficial.
- **Versão:** a verificação precisa do Cosign v3, porque o v3 grava a assinatura no formato novo de bundle. O Cosign v2 responde "no signatures found".

Verificação (o digest aparece no log do job `publicar` e na página do pacote):

```bash
IMG=ghcr.io/deivison-costaa/urubu-do-pix@sha256:<digest>
ID="https://github.com/Deivison-Costaa/urubu-do-pix/.github/workflows/ci.yml@refs/heads/main"
ISS="https://token.actions.githubusercontent.com"
cosign verify "$IMG" --certificate-identity "$ID" --certificate-oidc-issuer "$ISS"
docker buildx imagetools inspect "$IMG" --format '{{ json .Provenance }}'   # proveniência SLSA
```
