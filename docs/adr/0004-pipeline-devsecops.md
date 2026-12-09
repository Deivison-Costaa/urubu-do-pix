# ADR-0004: Pipeline DevSecOps com imagens distroless, SBOM e assinatura

- **Status:** Aceito
- **Data:** 2026-11-04
- **Responsável:** Herlan Alef de Lima Nascimento

## Contexto

O projeto tem cinco serviços, três pessoas commitando e uma entrega final que exige código funcional e testado. Ataques à cadeia de suprimentos (dependência comprometida, action do GitHub sequestrada, imagem trocada no registro) são hoje um dos vetores mais comuns, e o enunciado valoriza DevSecOps e supply chain security. O critério C7 prevê canary do antifraude com rollback automático, o que exige imagens versionadas e confiáveis.

## Decisão

**GitHub Actions** em todo push e pull request para a `main` (`.github/workflows/ci.yml`):

| Job | O que faz |
|---|---|
| Testes Go | `gofmt`, `go mod tidy -diff`, `go vet`, testes com `-race` e relatório de cobertura |
| Lint | golangci-lint com `gosec`, `errorlint`, `bodyclose`, `noctx` e outros |
| Segurança | `govulncheck` (vulnerabilidades alcançáveis no código) e Trivy no repositório (dependências, segredos, Dockerfile) |
| Imagens | build de cada serviço (descoberto pelas pastas de `cmd/`), Trivy na imagem e SBOM SPDX com Syft |
| Fumaça | sobe o Docker Compose inteiro e roda `scripts/fumaca.sh` |
| Publicar | só na `main` do repositório oficial: push no GHCR, SBOM e proveniência SLSA anexados, assinatura keyless com Cosign |

**Imagem única e distroless:** um só Dockerfile, com `--build-arg SERVICO`, gera todas as imagens. O binário é estático (`CGO_ENABLED=0`) e a base é `distroless/static:nonroot`: sem shell nem gerenciador de pacotes, com poucos MB e quase nada para o scanner achar. O healthcheck é um subcomando do próprio binário (`/servico healthcheck`), porque não existe curl na imagem.

**Cadeia de suprimentos:**

- actions fixadas por SHA de commit, não por tag (tags podem ser movidas por quem comprometer o repositório da action);
- Dependabot semanal para módulos Go, imagens base e actions;
- Go sempre no patch mais recente da versão (`1.26.x`), não na versão mínima do `go.mod`: a primeira execução do pipeline foi barrada pelo govulncheck justamente por isso (28 vulnerabilidades da biblioteca padrão da 1.26.0);
- permissões mínimas: `contents: read` por padrão; `packages: write` e `id-token: write` só no job de publicação;
- assinatura keyless (Sigstore): sem chave privada para guardar; a identidade é o workflow do repositório, registrada no log de transparência Rekor.

**No Projeto 03:** Argo Rollouts no kind faz o canary do antifraude, com análise automática da taxa de erro no Prometheus (C7), e uma política de admissão só aceita imagens assinadas por este workflow.

## Alternativas consideradas

- **GitLab CI ou Jenkins:** o repositório está no GitHub, e Actions não exige infraestrutura própria.
- **Imagem Alpine ou Debian slim:** traz shell e pacotes, o que aumenta a superfície de ataque e os alertas de CVE sem benefício para um binário estático.
- **Cosign com par de chaves:** a chave privada viraria um segredo a proteger e rotacionar; o keyless usa a identidade OIDC do próprio workflow.
- **Actions por tag (`@v4`):** mais legível, mas confia que a tag não será movida para um commit malicioso.

## Consequências

- **Positivas:** todo PR mostra testes, lint, CVEs e se o ambiente sobe; vulnerabilidade alta ou crítica com correção disponível quebra o build; qualquer pessoa pode verificar a origem de uma imagem com `cosign verify`.
- **Negativas:** o pipeline completo leva alguns minutos; o scanner pode barrar o build por uma CVE nova numa dependência que não mudou (é proposital, e a correção vem pelo Dependabot).
- **Obrigatório:** nada vai para a `main` com o CI vermelho; serviço novo em `cmd/` ganha imagem automaticamente.

## Validação

- O próprio pipeline é a evidência: cada execução fica registrada no GitHub Actions.
- `cosign verify ghcr.io/deivison-costaa/urubu-do-pix/<serviço> --certificate-identity-regexp 'https://github.com/Deivison-Costaa/urubu-do-pix/.*' --certificate-oidc-issuer https://token.actions.githubusercontent.com`
- P03: um deploy de versão com erro induzido no antifraude volta sozinho para a versão anterior (C7).

## Revisão no Projeto 03 (2026-12)

**O que mudou.**

- **Imagem única.** No P02, um Dockerfile com `--build-arg SERVICO` gerava uma imagem por serviço. Agora uma só imagem traz todos os binários de `cmd/*` (`deploy/docker/Dockerfile`: build em `golang:1.27.4-alpine`, execução em `gcr.io/distroless/static-debian12:nonroot`), e cada serviço escolhe o seu pelo `entrypoint`. O healthcheck é o binário `/app/healthcheck`, porque a imagem não tem curl nem shell. Assim o build, o scan, o SBOM e a assinatura são feitos uma vez, e o Compose, o canary e o autoscaling usam exatamente a mesma imagem.
- **Pipeline unificado.** O `ci.yml` do P02 e o do protótipo viraram um só (detalhes em [.github/README-ci.md](../../.github/README-ci.md)):

| Job | O que faz |
|---|---|
| `go` | `gofmt`, `go mod tidy -diff`, `go vet` (também com as tags `integration`, `e2e`, `chaos` e `canary`), testes com `-race` e cobertura, e os testes de integração com Testcontainers |
| `lint` | golangci-lint 2.15.0 com o `.golangci.yml` unido (inclui o gosec) |
| `seguranca` | govulncheck 1.9.0 e Trivy 0.75.0 no repositório (vulnerabilidades, segredos e configuração), com as exceções justificadas em `.trivyignore.yaml` |
| `imagem` | build da imagem única, Trivy na imagem e SBOM SPDX (Syft) |
| `ambiente` | sobe o Compose inteiro, roda o teste de fumaça e o `make e2e` |
| `publicar` | só no push para a `main` do repositório oficial: GHCR, SBOM e proveniência SLSA anexados, assinatura keyless com Cosign 3 |

- **Mantidos do P02:** actions fixadas por SHA, permissões mínimas (`packages: write` e `id-token: write` só em `publicar`), Dependabot semanal (Go, imagens e actions), Go no patch mais recente (`1.27.x`) e `concurrency` que não cancela a publicação na `main`.
- **Saíram:** o upload de SARIF para o *code scanning* e o gosec num job à parte, que o protótipo tinha. O upload exige GitHub Advanced Security num repositório privado; o gosec continua dentro do golangci-lint.
- **Não implementado:** a política de admissão que só aceitaria imagens assinadas. O canary e o autoscaling rodam em clusters kind locais, com a imagem carregada por `kind load docker-image`, sem registro; a assinatura é verificável no GHCR, mas nada no cluster a exige. Fica como evolução.

**Verificação da assinatura:**

```bash
cosign verify ghcr.io/deivison-costaa/urubu-do-pix:<tag> \
  --certificate-identity-regexp 'https://github.com/Deivison-Costaa/urubu-do-pix/.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

**Verificado antes do envio:** o workflow passou no actionlint sem apontamentos; o lint unido terminou com zero apontamentos; os comandos do Trivy, rodados localmente com o mesmo `.trivyignore.yaml`, não acharam vulnerabilidade HIGH ou CRITICAL com correção disponível, nem no repositório nem na imagem. As execuções no GitHub Actions ficam registradas no próprio repositório.
