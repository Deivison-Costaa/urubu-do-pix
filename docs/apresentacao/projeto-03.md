---
marp: true
lang: pt-BR
paginate: true
title: Urubu do Pix · Projeto 03
style: |
  section { font-family: "Inter", "Helvetica Neue", Arial, sans-serif; font-size: 25px; padding: 50px 64px; color: #1b2733; }
  h1 { color: #0b4884; font-size: 44px; }
  h2 { color: #0b4884; font-size: 34px; margin-bottom: 12px; }
  table { font-size: 19px; }
  th { background: #0b4884; color: #fff; }
  code { background: #eef3f9; color: #0b4884; }
  section.capa { background: #0b4884; color: #fff; justify-content: center; }
  section.capa h1, section.capa h2 { color: #fff; }
  .quem { position: absolute; top: 22px; right: 64px; font-size: 16px; color: #5b6b7b; }
  section.capa .quem { color: #c7d9ee; }
  img[alt~="centro"] { display: block; margin: 0 auto; }
---

<!-- _class: capa -->
<!-- _paginate: false -->

# Urubu do Pix

## Pagamentos instantâneos distribuídos

O meme promete multiplicar o dinheiro. O sistema garante que nenhum centavo é criado ou perdido.

Projeto 03 · Engenharia de Sistemas Distribuídos 2026.2
Deivison · Giancarlo · Herlan

<!-- Deivison (15 s): apresenta o grupo e o mote. Ordem: contexto e arquitetura (Deivison), bancos e mensageria (Giancarlo), borda e entrega (Herlan), demo ao vivo, resultados. -->

---

<div class="quem">Deivison</div>

## O problema

<style scoped>table { font-size: 22px; }</style>

Ana, do **Banco Carcará**, envia **R$ 100** para Carla, do **Banco Gavião**. São **três bancos de dados**, de três participantes independentes:

**Carcará debita Ana → SPI move as reservas → Gavião credita Carla**

| Se no meio do caminho... | Sem tratamento | Resolvido por |
|---|---|---|
| o Carcará debita e cai antes de avisar o SPI | R$ 100 **somem** | Outbox |
| a mesma mensagem chega duas vezes | Carla recebe **R$ 200** | idempotência |
| o Gavião nunca responde | pagamento **preso** | prazo de aceite e estorno |

Não existe transação distribuída (2PC) entre instituições. **A garantia tem de vir da arquitetura.**

<!-- Deivison (40 s): o problema não é fazer uma API de pagamento, é manter a soma dos saldos sem transação global. Cada linha volta adiante: a Outbox e a SAGA comigo, a idempotência com o Giancarlo. -->

---

<div class="quem">Deivison</div>

## Critérios de sucesso

| # | Critério | Meta |
|---|---|---|
| C1 | Conservação | somando o saldo de todo mundo, o total é o mesmo antes e depois de qualquer teste |
| C2 | Idempotência | a mesma ordem enviada 10.000 vezes move o dinheiro uma vez só |
| C3 | Desempenho | com 300 pagamentos por segundo durante 10 min, 99% terminam em até 2 s |
| C4 | Resiliência | rede cortada sob carga: até 30 s depois de voltar, nenhum pagamento fica preso |
| C5 | Degradação | se o antifraude cair, o disjuntor abre em até 5 s e os pagamentos pequenos continuam |
| C6 | Segurança | toda chamada sem credencial é recusada; consulta de chaves em massa é bloqueada |
| C7 | Deployment | versão nova do antifraude com defeito é detectada e desfeita sozinha |

<!-- Deivison (25 s): as metas são as da proposta, sem mudança. Todas têm um teste automático, e os resultados estão no fim. -->

---

<div class="quem">Deivison</div>

## C4 nível 2: containers

<style scoped>p { font-size: 20px; margin: 6px 0; }</style>

![w:1010 centro](img/p03-c4-containers.png)

Toda chamada HTTP entre serviços é **mTLS**. Um **PostgreSQL por serviço**, cada um na própria rede. Prometheus, Grafana e Jaeger observam todos.

<!-- Deivison (35 s): cinco serviços Go, todos na mesma imagem, com o PSP em três instâncias; um PostgreSQL por serviço, cada um numa rede interna; o Redpanda liga os bancos ao SPI. Síncrono só onde precisa de resposta na hora (DICT e antifraude); o que mexe em saldo anda por mensagem. Toda chamada HTTP entre serviços é mTLS. -->

---

<div class="quem">Deivison · ADR-0006</div>

## O que mudou desde o Projeto 02

<style scoped>li { font-size: 23px; }</style>

- O código veio de um **protótipo de outubro**, feito com agentes de IA, revisado pela equipe e dividido por frente
- Do P02 ficaram as **decisões** (ADRs 0001 a 0005, revisados), as redes segmentadas, os containers endurecidos, o CI e o teste de fumaça
- **Três bancos** (Carcará, Gavião e Coruja), no lugar de Alfa e Beta
- O SPI **bloqueia o valor antes do aceite** (hold), em vez de debitar a reserva depois
- Tópicos `pix.orders`, `pix.responses` e `pix.psp.<ISPB>`; **retry sem limite**, DLQ só para erro permanente
- Na borda, **JWT do Keycloak, OPA e mTLS** entre todos os serviços; Jaeger para os traces
- **14 ADRs**: os 5 do P02 e 9 novos

<!-- Deivison (40 s): explicar por que o protótipo virou a implementação (ADR-0006): portar para os nomes do P02 reescreveria cerca de 45 mil linhas e jogaria fora as medições. O uso de IA está declarado no README e no registro. -->

---

<div class="quem">Deivison · ADR-0001</div>

## SAGA orquestrada pelo SPI, com hold

![h:455 centro](img/p03-saga-hold.png)

Cada passo é **uma transação local** com outbox e inbox. O hold faz do aceite uma mudança local no SPI: **reservas + valor bloqueado = total inicial**, a todo instante.

<!-- Deivison (45 s): o hold é a mudança principal em relação ao P02. Com o valor já bloqueado, o aceite não falha por falta de saldo. O prazo de 10 s é gravado e comparado no banco do SPI, então o relógio dos containers não importa; uma varredura a cada 1 s devolve o que venceu. Carla só recebe depois da liquidação. -->

---

<div class="quem">Deivison · ADR-0009 e ADR-0010</div>

## O C3 falhou primeiro

Primeira medição (outubro): **p99 fim a fim de 27,4 s**, meta de 2 s.

O diagnóstico com traces no Jaeger e `pg_stat_activity` achou dois pontos de serialização:

| Causa | Correção | Benchmark |
|---|---|---|
| `pg_notify` na transação da outbox: lock global do banco até o fsync | relay por polling, sem `NOTIFY` | 1.576 → 6.535 commits/s |
| uma linha de reserva por banco, disputada por todo pagamento | reserva em **16 partes** | p99 de 197 ms → 19,4 ms |

Depois: **p99 de 0,234 s**. Na versão final, medida em 30/11: **0,954 s**.

<!-- Deivison (40 s): a lição é medir antes de acreditar; os testes passavam e o gargalo só apareceu sob carga. A versão final tem p99 maior que a de outubro: a mediana é a mesma (211 ms), a cauda cresceu, e a causa não foi isolada; continua com folga na meta. Passo para o Giancarlo. -->

---

<div class="quem">Giancarlo</div>

## Idempotência ponta a ponta

Quatro barreiras contra débito ou crédito em dobro:

1. **Idempotency-Key** na API: repetir o `POST` devolve o mesmo pagamento (200), sem novo débito
2. **EndToEndId** como chave: da mensagem no Kafka e da transferência no SPI (`ON CONFLICT DO NOTHING`)
3. **Inbox**: o id da mensagem gravado na mesma transação do efeito
4. **Guarda de estado**: `SELECT ... FOR UPDATE` e só a transição válida é aplicada

**C2:** 12.000 reenvios da mesma ordem direto no tópico, 2.000 deles em corrida com o original → **0 liquidações em dobro**, nenhuma mensagem na DLQ.

<!-- Giancarlo (50 s): o Kafka entrega pelo menos uma vez, então repetição é normal, não exceção. Dos 10.000, metade usa o mesmo id de mensagem (a inbox segura) e metade ids novos, como se viessem de outro produtor (só a guarda de estado do SPI segura). -->

---

<div class="quem">Giancarlo · ADR-0002 e ADR-0009</div>

## Outbox, relay, retry e DLQ

- **Outbox:** o débito e a mensagem na **mesma transação**; nunca divergem
- **Relay:** lê a outbox em ordem (`FOR UPDATE SKIP LOCKED`, lotes de 500), publica com produtor idempotente e `acks=all`, e só então marca como publicada
- **12 partições** por tópico, um *worker* por partição: um registro em retry trava só a própria partição
- **Retry sem limite** (100 ms a 5 s) para erro transitório; **DLQ só para erro permanente**, como payload inválido

Numa fila que move dinheiro, **travar e alertar** é melhor que descartar.

**Medido:** SPI derrubado por 10 s sob carga → os **1.200** pagamentos terminaram liquidados. Banco do pagador reiniciado → **599** liquidados.

<!-- Giancarlo (50 s): no P02 a mensagem ia para a DLQ depois de N tentativas; uma queda longa do banco mandaria ordens de dinheiro para a DLQ. Agora a queda só atrasa: quando o serviço volta, a partição anda. -->

---

<div class="quem">Giancarlo · ADR-0005</div>

## Auditor de invariantes

Fora dos bancos: só lê APIs, por mTLS. É o **juiz de todo teste**.

| Sempre (inclusive sob carga) | Em repouso |
|---|---|
| reservas + bloqueado = total inicial | soma global conservada |
| nenhuma liquidação em dobro | cada banco lastreado pela reserva |
| razão de cada banco = saldos | todo pagamento em estado final |
| | SPI e bancos conciliados |

**Repouso provado, não suposto:** duas leituras idênticas, com pelo menos 1 s entre elas.

Em outubro, o PC travou no meio de transações (reboot forçado): **353.486 transferências conciliadas, soma exata**. Em 30/11, todo cenário fechou com **150.000.000 centavos**.

<!-- Giancarlo (50 s): sem prova de repouso o auditor daria falso alarme ou, pior, falso aprovado. As invariantes de "sempre" vigiam a carga; as de repouso fecham cada cenário. -->

---

<div class="quem">Giancarlo · ADR-0013</div>

## Caos sob carga

| Falha injetada | Resultado | Auditor |
|---|---|---|
| **C4:** PSP recebedor fora da rede por 20 s | 1.095 afetados, todos finais **3,6 s** depois de voltar (961 liquidados, 134 devolvidos) | OK |
| SPI derrubado (`docker kill`) por 10 s | 1.200 de 1.200 liquidados | OK |
| PSP recebedor derrubado | 1.108 aceitos: 1.084 liquidados, 24 devolvidos pelo prazo | OK |
| Banco do pagador reiniciado | 599 liquidados | OK |
| Antifraude fora e lento (Toxiproxy) | ver C5, com o Herlan | OK |

Todos sob carga, sem intervenção humana.

<!-- Giancarlo (60 s): o C4 é feito desconectando o container da rede, não com o Toxiproxy; o Toxiproxy fica no link do antifraude. Os devolvidos são os que venceram o prazo de 10 s com o recebedor fora: o dinheiro volta para quem pagou. Passo para o Herlan. -->

---

<div class="quem">Herlan · ADR-0003</div>

## Zero Trust na borda e entre serviços

1. **Keycloak** emite o JWT; o **Envoy** confere assinatura (JWKS), emissor e expiração
2. **OPA** autoriza: papel `cliente` e banco do token igual ao banco da rota
3. **mTLS** com CA própria: cada serviço só aceita o CN que pode chamá-lo
4. **Rede segmentada** (cada serviço só alcança o próprio banco) e containers somente leitura, sem capabilities

**C6:** **19/19** chamadas inválidas recusadas na borda (sem token, token adulterado, `alg=none`, token de outro banco...) e **31/31** no mTLS (sem certificado, CA estranha, CN sem permissão).

<!-- Herlan (55 s): duas fronteiras: quem é o usuário (JWT e OPA) e quem é o serviço (CN). O OPA falha fechado: fora do ar, a borda responde 503. Limite conhecido: o listener do gateway é HTTP no laboratório. -->

---

<div class="quem">Herlan · ADR-0008</div>

## DICT contra varredura de chaves

- **Cache-aside** no Redis (5 min), com o PostgreSQL como fonte
- **Token bucket** em Lua, atômico no Redis: um balde por **pagador** (100 fichas, 10/s) e um por **PSP**
- Consulta a chave **inexistente** custa **21 fichas**: quem varre esgota rápido; quem paga chaves reais gasta 1
- Redis fora: o limite **falha aberto** e a consulta vai ao PostgreSQL

**Medido:** varredura bloqueada na **6ª tentativa** (429, `Retry-After: 1`), sem afetar outro pagador.

<!-- Herlan (50 s): a varredura de chaves é um golpe real do Pix, usado para levantar dados pessoais. O limite saiu do gateway e foi para o DICT, porque quem consulta a chave é o PSP. -->

---

<div class="quem">Herlan · ADR-0007</div>

## Antifraude: disjuntor e hedging

| Mecanismo | Como funciona |
|---|---|
| Hedging | sem resposta em 80 ms, segunda tentativa em paralelo; a perdedora é cancelada |
| Circuit breaker | abre com ≥ 50% de falhas em 10 s ou 5 falhas seguidas; tenta de novo depois de 5 s |
| Contingência | antifraude indisponível: até R$ 1.000 aprova e marca `fraud_fallback`; acima, recusa |

**C5:** disjuntor aberto em **316 ms**. R$ 500 aprovado em contingência, R$ 2.000 recusado. Fechou 2 s depois de o antifraude voltar.

**Hedging:** com 250 ms de latência injetada, 50 segundas tentativas para 50 pagamentos, todos liquidados.

<!-- Herlan (55 s): implementação própria em pkg/resilience, sem biblioteca. O breaker fica por fora e o hedging por dentro, com timeout de 300 ms por tentativa. -->

---

<div class="quem">Herlan · ADR-0004 e ADR-0012</div>

## DevSecOps e canary

**CI em todo PR e push na `main`:** testes com `-race` e integração (Testcontainers) · lint com gosec · govulncheck · Trivy no repositório e na imagem · SBOM · Compose inteiro com fumaça e e2e. Na `main`: imagem assinada com **Cosign**.

**Canary do antifraude** (kind + Argo Rollouts):
`20%` → análise → `50%` → análise → `100%`
A análise lê no Prometheus a taxa de 5xx **só dos pods novos**, a cada 20 s: **≥ 1%** é falha, e a segunda falha aborta.

**C7:** versão com 5% de erro **abortada sozinha em 41,3 s**; versão boa promovida em 2 min 04 s, com 0 respostas 5xx.

<!-- Herlan (50 s): medir só os pods novos é o que torna o canary sensível: misturado aos pods estáveis, o erro ficaria diluído. Agora a demo ao vivo, cada um com a sua parte (2 min). -->

---

<div class="quem">Deivison</div>

## Resultados (30/11/2026)

| # | Meta | Medido |
|---|---|---|
| C1 | soma intacta em todo cenário | ✅ 7 invariantes OK em todos, inclusive com quedas |
| C2 | 0 duplicatas em 10.000 reenvios | ✅ 0 em 12.000 |
| C3 | p99 ≤ 2 s a 300/s por 10 min | ✅ 0,954 s, 179.885 aceitos, 0 erros |
| C4 | afetados finais ≤ 30 s | ✅ 3,6 s |
| C5 | disjuntor abre ≤ 5 s | ✅ 316 ms |
| C6 | 100% recusadas | ✅ 19/19 e 31/31 |
| C7 | canary ruim volta sozinho | ✅ abortado em 41,3 s |

**Autoscaling (outubro):** réplicas sobem e descem com HPA e KEDA, mas numa máquina só o teto foi de ~500 a 700 Pix/s, limitado pelo disco.

<!-- Deivison (30 s): Ryzen 9 9900X, 32 GB, tudo local. Num notebook, fumaça, e2e e caos passaram e o C3 não: o SSD perdeu velocidade de escrita depois de ~66 GB gravados. Os arquivos de cada medição estão em docs/resultados. -->

---

<div class="quem">Todos</div>

## Lições aprendidas

- **Deivison:** medir antes de acreditar. Os testes passavam e o C3 falhou; o gargalo só apareceu com trace e `pg_stat_activity` sob carga.
- **Giancarlo:** numa fila que move dinheiro, travar é melhor que descartar, e o auditor só pode aprovar um repouso que provou.
- **Herlan:** health check não é identidade. O Envoy manteve um endereço que passou a ser de outro banco; o mTLS recusou, e a correção foi tirar do cluster o host que sai do DNS.

<!-- Todos (30 s, cerca de 10 s cada). Rascunho: cada um ajusta a própria lição com as suas palavras antes da apresentação. -->

---

<!-- _class: capa -->
<!-- _paginate: false -->

# Perguntas?

github.com/Deivison-Costaa/urubu-do-pix

<!-- Perguntas prováveis: por que não 2PC; por que o p99 de novembro é maior que o de outubro (cauda, causa não isolada); o que acontece se o Redpanda cair (para tudo, limite conhecido); quanto do código é de IA (protótipo, ADR-0006 e registro). -->
