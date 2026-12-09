# Testes de carga (k6)

Scripts de carga do Urubu do Pix. O principal é o `pix.js`, que mede o critério **C3**:
p99 fim a fim ≤ 2 s a 300 pagamentos/s durante 10 minutos.

## Arquivos

| Arquivo | O que faz |
|---|---|
| `pix.js` | Teste do C3: 300 pagamentos/s por 10 min (padrão). |
| `smoke.js` | Checagem rápida do ambiente: 10 pagamentos/s por 30 s. Não é o teste do C3. |
| `lib.js` | Lógica comum aos dois (configuração, tokens, iteração, resumo). |
| `results/` | Saída dos testes (`summary.json`, `summary-smoke.json`). Não versionada; o `.gitkeep` mantém o diretório, porque o k6 não cria diretórios ao gravar o resumo. |

## Pré-requisitos

- O sistema no ar pelo Docker Compose (gateway, Keycloak, Prometheus e os PSPs).
- O serviço `k6` (profile `load`, imagem `grafana/k6:2.3.0`) definido no `compose.yaml`. Ele
  monta `./tests/load` em `/scripts` como somente leitura, e `./tests/load/results` em
  `/scripts/results`, que é a única pasta gravável. Os scripts só gravam o resumo ali.

## Como rodar

```bash
# Teste do C3: 300 pagamentos/s por 10 min (equivalente a `make load`)
docker compose --profile load run --rm k6 run /scripts/pix.js

# Checagem rápida do ambiente (30 s)
docker compose --profile load run --rm k6 run /scripts/smoke.js

# Execução reduzida, para ensaiar (100/s por 2 min)
docker compose --profile load run --rm -e RATE=100 -e DURATION=2m k6 run /scripts/pix.js
```

Para validar a sintaxe sem subir o sistema (no Git Bash, use `MSYS_NO_PATHCONV=1` antes do `docker run`):

```bash
docker run --rm -v "$PWD/tests/load:/scripts" grafana/k6:2.3.0 inspect /scripts/pix.js
docker run --rm -v "$PWD/tests/load:/scripts" grafana/k6:2.3.0 inspect /scripts/smoke.js
```

### Variáveis de ambiente

| Variável | Padrão (`pix.js`) | Padrão (`smoke.js`) | Significado |
|---|---|---|---|
| `GATEWAY_URL` | `http://gateway:8080` | igual | Gateway da API pública (`/psp-<slug>/v1/...`). |
| `KEYCLOAK_URL` | `http://keycloak:8080` | igual | Emissor de tokens (`/realms/urubu/...`). |
| `PROMETHEUS_URL` | `http://prometheus:9090` | igual | Usado só no resumo final, para o p99 do servidor. |
| `RATE` | `300` | `10` | Pagamentos por segundo (taxa de chegada). |
| `DURATION` | `10m` | `30s` | Duração do cenário (formato do k6: `30s`, `2m`, `10m`). |
| `USERS_PER_PSP` | `50` | `50` | Usuários por PSP, de 1 a 50 (o seed cria 50 contas por banco). |
| `PRE_ALLOCATED_VUS` | `200` | `20` | VUs criados no início. |
| `MAX_VUS` | `1000` | `100` | Teto de VUs. Se faltar VU, o k6 descarta iterações (ver abaixo). |

O setup obtém um token por usuário (150 com o padrão). Cada iteração sorteia o pagador (um dos
150 usuários) e o recebedor: outro PSP em 85% dos casos, o mesmo PSP (transferência interna) em
15%. O valor fica entre R$ 1,00 e R$ 50,00.

## O que cada métrica significa

Resumo impresso ao fim do teste (e gravado em `results/summary.json`):

- **Iterações concluídas / descartadas**: `descartadas` são as iterações que o k6 não conseguiu
  iniciar porque não havia VU livre. Se houver descartadas, o gerador não sustentou a taxa alvo e o
  teste **não** representa a carga pedida.
- **aceitos (202)**: pagamentos criados. **rejeitados pelo negócio (422)**: saldo insuficiente,
  antifraude ou chave inexistente. Contam como resposta válida, não como erro.
- **erros**: qualquer outra resposta (429, 5xx, falha de rede).
- **payments_ok_rate** (limite > 99%): fração de respostas válidas (aceitas ou rejeitadas pelo
  negócio).
- **http_req_failed** (limite < 1%): fração de respostas HTTP de erro. O 422 não entra aqui.
- **create_payment p(99)** (limite < 500 ms): latência do POST como o cliente vê. É um limite da
  chamada, **não** o C3.
- **pix_e2e_observed** (amostra de 1% das iterações): tempo medido pelo cliente, do envio do POST
  até a primeira leitura de `GET /v1/payments/{e2e}` com estado final (qualquer coisa além de
  `PENDING`). A leitura é feita a cada 200 ms, então a resolução é de ~200 ms, e o tempo inclui a
  sobrecarga do HTTP. Por começar antes do débito, costuma ser maior que a métrica do servidor.
  `pix_e2e_observed_samples` dá o tamanho da amostra; `pix_e2e_observed_timeout` conta as amostras
  que não chegaram a estado final em 10 s.
- **Fim a fim no servidor (`pix_e2e_latency_seconds`)**: a métrica que vale para o C3. O PSP
  recebedor registra o tempo do débito no pagador até o crédito no recebedor. O script calcula
  `histogram_quantile(0.99, ...)` sobre a janela do teste inteiro (`rate(...[DURATION])`).

## Como ler o C3

O bloco `C3` do resumo tem três estados e, quando aplicável, duas condições:

```
C3 (p99 fim a fim <= 2 s a 300/s): PASSOU
  p99 do servidor 0.742 s (<= 2 s): ok
  taxa sustentada 100.00% (>= 99%): ok
```

- **PASSOU**: o p99 do servidor é ≤ 2 s **e** o gerador sustentou a taxa (menos de 1% de
  iterações descartadas).
- **NÃO PASSOU**: o p99 passou de 2 s, ou a taxa não foi sustentada. Veja qual das duas linhas
  está em `acima` ou `abaixo`.
- **NÃO AVALIADO**: o Prometheus não respondeu, ou a série de `pix_e2e_latency_seconds` veio vazia.
  Confira o aviso logo acima, em `Fim a fim no servidor`.
- No `smoke.js` o veredito não se aplica (a taxa é outra e a duração é curta): o p99 aparece só
  como informação.

O veredito é impresso, mas o código de saída do k6 reflete só os thresholds (`99` quando um
threshold falha). Um C3 não atingido não muda o código de saída; confira o texto do bloco `C3`.

## Cuidados ao interpretar

- **Janela e defasagem do Prometheus.** O Prometheus coleta a cada 5 s. A consulta roda logo ao
  fim do teste, então as últimas amostras podem não ter sido coletadas ainda. O efeito sobre o p99
  de uma janela de 10 min é pequeno.
- **Transferências internas.** O contrato (seção 10) descreve `pix_e2e_latency_seconds` como
  registrado pelo PSP recebedor ao creditar. Como as transferências internas (15% das iterações)
  não passam pelo SPI, convém confirmar com quem implementa o PSP se elas também entram nesse
  histograma. Se não entrarem, o p99 do servidor reflete só os 85% entre bancos.
- **Validade do token.** O token dura 1 h e não é renovado. Teste mais longo que ~55 min passa a
  receber 401, contado como erro.
- **Memória do setup.** Cada VU recebe uma cópia do mapa de tokens. Os testes com a stack real
  (JWTs maiores que os de teste) devem acompanhar a memória com 1000 VUs. Isso não foi medido.
