# ADR-0007: Resiliência nas chamadas síncronas com circuit breaker e request hedging próprios, e fallback por limite de valor

- **Status:** Aceito
- **Data:** 2026-10-08
- **Responsável:** Herlan Alef de Lima Nascimento
- **Relacionados:** [stack: Go](../arquitetura/stack.md#go), [ADR-0008](0008-dict-cache-aside-e-token-bucket.md), [ADR-0012](0012-kubernetes-local-e-canary.md)

## Contexto

Antes de debitar, o PSP pagador faz duas chamadas síncronas: ao **DICT** (resolver a chave) e ao **antifraude** (score). O antifraude é uma consulta **idempotente e determinística** (mesma entrada, mesmo score), então pode ser repetida sem efeito colateral. Os critérios relevantes são:

- **C5:** com o antifraude fora do ar, o circuit breaker abre em até 5 s e os pagamentos abaixo do limite configurado continuam aprovados;
- **C3:** p99 fim a fim de 2 s; a latência de cauda do antifraude pesa na criação do pagamento.

Retentar sem limite uma dependência doente piora o problema (tempestade de retentativas); bloquear todo pagamento quando o antifraude cai derruba a disponibilidade; aprovar tudo sem score expõe valores altos.

## Decisão

Implementar os padrões em **`pkg/resilience`, sem biblioteca**: `CircuitBreaker`, `Hedge` e `Retry`. O PSP compõe o primeiro e o segundo na chamada ao antifraude (`internal/psp/antifraude.go`): **o breaker por fora, o hedging por dentro**, e um timeout por tentativa.

| Mecanismo | Parâmetros padrão (variáveis de ambiente) |
|---|---|
| Timeout por tentativa | 300 ms (`ANTIFRAUDE_TIMEOUT`) |
| Hedging | segunda tentativa em paralelo se a primeira não respondeu em 80 ms (`ANTIFRAUDE_HEDGE_DELAY`); máximo 2 tentativas; falha rápida dispara a segunda na hora; a perdedora é cancelada |
| Circuit breaker | abre com taxa de falhas ≥ 0,5 e pelo menos 10 chamadas na janela deslizante de 10 s (10 baldes), **ou** 5 falhas consecutivas; aberto por 5 s; meio-aberto admite 3 chamadas de teste (todas ok fecham, uma falha reabre) (`CB_*`) |
| Fallback por valor | com o antifraude indisponível (erro, timeout ou circuito aberto): até R$ 1.000,00 (`FRAUD_FALLBACK_LIMIT_CENTS=100000`) aprova com `fraud_fallback=true` gravado no pagamento; acima disso, 422 `FRAUD_CHECK_UNAVAILABLE` |

Detalhes do breaker: a função roda fora do mutex; cada mudança de estado incrementa uma **geração** e resultados de chamadas admitidas antes dela são descartados; a transição aberto → meio-aberto é preguiçosa; cancelamento por quem chama não conta como falha. O estado vira a métrica `circuit_breaker_state{name="antifraude"}` (0 fechado, 1 meio-aberto, 2 aberto).

O **DICT** usa só `Retry` (2 tentativas, espera de 25 a 100 ms com *full jitter*, timeout de 1 s por tentativa), e apenas para erro de transporte; 404 e 429 são respostas definitivas. **Não há breaker no DICT** (ver consequências).

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| `sony/gobreaker` | Pequena e testada, mas só cobre o breaker (usa uma janela fixa, `Interval`, para zerar contadores, em vez de janela deslizante); hedging e retry teríamos de escrever de qualquer jeito. Nova dependência também exigiria aprovação (contrato, seção 9). |
| `failsafe-go` | Cobre o mesmo escopo (retry, breaker, hedge, timeout, fallback) e seria a opção de menor código. Escolhemos escrever os padrões por controle do comportamento (geração, classificação de erro, métricas, relógio injetável nos testes) e para a equipe entender e demonstrar cada um. O custo é manter `pkg/resilience` (quatro arquivos, cerca de 900 linhas, boa parte comentários). |
| Malha de serviços / Envoy como proxy de saída (outlier detection, circuit breaking de infraestrutura) | Funciona sem código, mas não toma a **decisão de negócio** do fallback (aprovar até certo valor) e não existe malha no Compose. |
| Só timeout e retry | Retentar uma dependência fora do ar amplifica a carga e gasta o tempo do pagamento a cada chamada; o breaker devolve a falha em microssegundos. |
| Falhar fechado (recusar tudo) ou abrir (aprovar tudo) | O primeiro derruba a disponibilidade; o segundo ignora o risco. O limite por valor é o meio-termo, ajustável por configuração. |

## Consequências

- **Positivas:** os três padrões têm testes unitários com relógio injetado (`pkg/resilience/*_test.go`, `scenario_test.go`) e de caos (`TestC5AntifraudeDown`, `TestHedgingUnderLatency`); métricas `psp_antifraude_calls_total{result}`, `psp_antifraude_hedges_total` e `circuit_breaker_state` alimentam o painel "Resiliência".
- **Custos:** código próprio para manter; o hedging duplica a carga no antifraude nos casos lentos (depois de 80 ms); o breaker é **por processo** (cada PSP tem o seu, o estado não é compartilhado).
- **Lacuna conhecida:** o DICT não tem circuit breaker. Com o DICT fora, cada pagamento espera até duas tentativas de 1 s (mais a espera entre elas) antes de responder 503; sob carga isso ocupa goroutines e conexões do PSP. Uma extensão natural é reutilizar o mesmo `CircuitBreaker`.
- **Risco de negócio assumido:** até R$ 1.000,00 por pagamento pode ser aprovado sem score enquanto o antifraude estiver fora; o valor é configurável e a marca `fraud_fallback` permite revisão posterior.
- **Parâmetros não calibrados:** os valores acima são os padrões do contrato. O tempo real para o breaker abrir (critério de 5 s) depende da taxa de chamadas, já que 5 falhas consecutivas ou 10 chamadas na janela são o gatilho. **A medir no Projeto 03** (`TestC5AntifraudeDown` mede o tempo até abrir).
