# ADR-0008: DICT com cache-aside no Redis e token bucket anti-varredura com penalidade por miss

- **Status:** Aceito
- **Data:** 2026-10-08
- **Responsável:** Herlan Alef de Lima Nascimento
- **Relacionados:** [ADR-0003](0003-zero-trust-borda-e-rede.md), [ADR-0007](0007-resiliencia-circuit-breaker-hedging-proprios.md)

## Contexto

Todo pagamento começa resolvendo a chave Pix no DICT: é o caminho crítico de leitura. Os vínculos mudam raramente (registro e remoção), então a leitura se beneficia de cache. Ao mesmo tempo, um diretório de chaves é alvo clássico de **varredura** (enumeração de chaves para descobrir quem tem conta), e uma varredura gera muitas respostas 404. O critério C6 exige que a varredura seja bloqueada acima do limite.

O limite precisa valer para todas as instâncias do DICT (estado compartilhado), ser atômico sob concorrência e cobrar mais de quem erra muito.

## Decisão

**Cache-aside no Redis** (`internal/dict/cache.go`, `handler.go`):

- Leitura: cache (`dict:key:<chave>`, TTL `DICT_CACHE_TTL` = 5 min) → em *miss*, PostgreSQL → repovoa o cache. **Só entradas existentes** são guardadas (sem cache negativo).
- Escrita: `PUT` e `DELETE` gravam no PostgreSQL e **invalidam** a chave. Se a invalidação falhar, ela é logada e a entrada velha vive até o TTL.

**Token bucket distribuído** (`pkg/ratelimit`, `internal/dict/limiter.go`): o estado de cada balde fica no Redis e a operação inteira (ler, repor, decidir, gravar) é um **script Lua**, atômico e com o relógio do próprio Redis (`TIME`).

- Dois baldes por consulta, nesta ordem: do **pagador** (`<ispb>` + `X-Payer-Id`; capacidade 100, reposição 10/s) e do **PSP** (capacidade 5000, reposição 2000/s). O pagador vem primeiro, para um varredor já bloqueado não consumir fichas do PSP.
- Cada consulta custa 1 ficha de cada balde. Uma consulta que dá **404 custa mais 20** (`DICT_MISS_PENALTY`), debitadas sem checar saldo (o balde pode ficar negativo, até `-capacidade`). Sem fichas: HTTP 429 com `Retry-After`; o PSP repassa o 429 ao cliente.
- Com os padrões, cada chave inexistente custa 21 fichas de um balde de 100: poucas consultas seguidas (da ordem de 5 a 6, por conta aritmética a partir da configuração, sem contar a reposição) esgotam o balde de quem varre, enquanto quem consulta chaves reais gasta 1 ficha.

**Falha do Redis não derruba a consulta.** O limitador falha **aberto** (`dict_ratelimit_errors_total`) e o cache cai para o PostgreSQL (`dict_cache_errors_total`). Um *guard* limita cada operação no Redis a 300 ms e, depois de uma falha, pula o Redis por 1 s (quarentena), para não pagar três timeouts por consulta.

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Cache em memória do processo | Mais rápido, mas por instância: a invalidação não alcança as outras e o limite de taxa não seria compartilhado. |
| Cache negativo (guardar o 404) | Aliviaria o banco numa varredura, mas atrasaria a visibilidade de chaves novas; a penalidade já contém a varredura. |
| Janela fixa (`INCR` + `EXPIRE`) | Permite o dobro do limite na virada da janela e não distingue rajada de taxa média. |
| Janela deslizante com log de eventos | Memória proporcional ao número de consultas por pagador. |
| *Leaky bucket* | Não admite rajadas legítimas curtas. |
| Serviço global de rate limit do Envoy (RLS) ou rate limit do gateway | O gateway só vê o tráfego externo; a consulta ao DICT é serviço a serviço. Também não cobra custo variável pelo resultado (404). |
| Memcached | Sem scripts atômicos; o token bucket exigiria `get`/`cas` com tentativas. |
| Falhar fechado quando o Redis cair | Pararia todos os pagamentos por causa de uma dependência de otimização e proteção. Escolhemos disponibilidade. |

## Consequências

- **Positivas:** leituras quentes não vão ao banco; varredura barrada com custo baixo; contadores e latência de consulta expostos em `dict_lookups_total{result=hit|miss|not_found|rate_limited}`.
- **Trade-off de segurança explícito:** com o Redis fora, a proteção anti-varredura **fica desligada** (fail-open) até ele voltar. O Redis do Compose é efêmero (`--save "" --appendonly no`): ao reiniciar, os baldes recomeçam cheios e o cache começa frio.
- **Identidade do pagador:** `X-Payer-Id` é informado pelo PSP (usa o `owner_id`). A confiança é a do mTLS (o CN define o ISPB do balde); um PSP malicioso poderia variar o identificador, e o balde por PSP é a segunda barreira.
- **Consistência:** uma invalidação perdida deixa a entrada velha por até 5 min; aceitável, pois vínculos mudam raramente.
- **Testes:** `tests/e2e` (`TestC6DictScanProtection`: bloqueio antes de 50 consultas, `Retry-After` presente, outro pagador não é afetado) e `internal/dict/integration_test.go` (Redis inalcançável e Redis travado). A taxa de acerto do cache e o efeito sobre o p99 são **a medir no Projeto 03**.
