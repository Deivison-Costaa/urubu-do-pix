---
marp: true
theme: urubu
lang: pt-BR
paginate: true
title: Urubu do Pix, Projeto 03
# Tema: tema-urubu.css (fontes em fontes/). Gráficos e diagramas: graficos/gerar.py.
# Para gerar, da raiz do repositório:
#   python docs/apresentacao/graficos/gerar.py
#   npx @marp-team/marp-cli --no-stdin docs/apresentacao/projeto-03.md --theme-set docs/apresentacao/tema-urubu.css --html --allow-local-files --pdf
# Notas do apresentador: o comentário "Nome (N s): ..." é a fala, com o tempo estimado a ~130 palavras/min;
# o comentário "Apoio: ..." não é falado, é material para responder perguntas.
---

<!-- _class: capa -->
<!-- _paginate: false -->

# Urubu do Pix

## Pagamentos instantâneos distribuídos, inspirados no Pix

<p class="promessa"><del>Mande R$ 100 e receba R$ 1.000.</del></p>
<p class="verdade">Aqui, saem R$ 100 e chegam R$ 100. Nenhum centavo é criado ou perdido.</p>

<p class="creditos"><strong>Deivison Costa, Giancarlo Silveira Cavalcante e Herlan Alef de Lima Nascimento</strong><br>Projeto 03, Engenharia de Sistemas Distribuídos 2026.2</p>

<!-- Deivison (15 s): Boa tarde. Somos Deivison, Giancarlo e Herlan. O meme do urubu do Pix promete multiplicar o dinheiro; o nosso sistema garante o contrário: nenhum centavo é criado ou perdido. -->

---

<!-- footer: 1. Contexto e problema -->
<!-- _header: '**Deivison**' -->

## O problema

Ana, do **Banco Carcará**, envia **R$ 100** para Carla, do **Banco Gavião**. São três participantes independentes, cada um com o próprio banco de dados:

<ol class="passos">
<li><b>Carcará</b>debita Ana</li>
<li><b>SPI</b>move as reservas</li>
<li><b>Gavião</b>credita Carla</li>
</ol>

| Se, no meio do caminho... | sem tratamento | resolvido por |
|---|---|---|
| o Carcará debita e cai antes de avisar o SPI | R$ 100 **somem** | Transactional Outbox |
| a mesma mensagem chega duas vezes | Carla recebe **R$ 200** | idempotência |
| o Gavião nunca responde | o pagamento fica **preso** | prazo de aceite e devolução |

<p class="tese">Não existe transação distribuída (2PC) entre instituições: a garantia tem de vir da arquitetura.</p>

<!-- Deivison (20 s): Ana, do Carcará, manda cem reais para a Carla, do Gavião. São três participantes, cada um com o próprio banco, e não existe transação distribuída entre instituições. Cada linha da tabela é um jeito real de perder ou criar dinheiro, e cada uma tem resposta na arquitetura. -->

---

<!-- _header: '**Deivison**' -->

## Critérios de sucesso

<div class="grande">

| | Critério | Meta |
|---|---|---|
| C1 | Conservação | a soma dos saldos é a mesma antes e depois de qualquer teste |
| C2 | Idempotência | a mesma ordem enviada 10.000 vezes move o dinheiro uma vez só |
| C3 | Desempenho | a 300 Pix/s por 10 min, 99% dos pagamentos terminam em até 2 s |
| C4 | Resiliência | rede cortada sob carga: nada preso 30 s depois de voltar |
| C5 | Degradação | antifraude fora: circuit breaker abre em ≤ 5 s, Pix pequeno segue |
| C6 | Segurança | chamada sem credencial recusada; varredura de chaves bloqueada |
| C7 | Deployment | versão do antifraude com defeito é detectada e desfeita sozinha |

</div>

<!-- Deivison (15 s): São sete critérios, com as metas da proposta, cada um com um teste automático e uma meta numérica. O C1, a conservação, é o mote do projeto. -->

---

<!-- footer: 2. Arquitetura e decisões -->
<!-- _header: '**Deivison**' -->

## Modelo C4, nível 2: containers

![w:1136 centro](graficos/arquitetura-containers.svg)

<!-- Deivison (20 s): São cinco serviços em Go; o PSP roda em três instâncias, uma por banco, e cada serviço tem o próprio PostgreSQL. Chamada síncrona, com mTLS, só no DICT e no antifraude. O que mexe em saldo anda por mensagem, pelo Redpanda. -->

---

<!-- _header: '**Deivison** ADR-0006' -->

## O que mudou desde o Projeto 02

| | Projeto 02 | Projeto 03 |
|---|---|---|
| Código | esqueletos dos serviços | protótipo de outubro feito com agentes de IA, revisado pela equipe e dividido por frente |
| Bancos | Alfa e Beta | Carcará, Gavião e Coruja |
| Liquidação | debita a reserva depois do aceite | bloqueia o valor antes do aceite (hold) |
| Erro na fila | DLQ depois de N tentativas | retry sem limite; DLQ só para erro permanente |
| Borda | Envoy com rate limit | JWT do Keycloak, OPA e mTLS entre todos os serviços |
| Decisões | 5 ADRs | 14 ADRs: os 5 do P02, revisados, e 9 novos |

<p class="nota">Ficaram do P02 as redes segmentadas, os containers endurecidos, o CI e o teste de fumaça. O uso de IA está declarado no README e em <code>docs/ia/registro.md</code>.</p>

<!-- Deivison (20 s): O código veio de um protótipo de outubro, feito com agentes de IA e revisado pela equipe. O ADR-0006 explica a decisão: portar para os nomes do P02 reescreveria cerca de 45 mil linhas. O uso de IA está declarado no README. -->

---

<!-- _header: '**Deivison** ADR-0001' -->

## SAGA orquestrada pelo SPI, com hold

<div class="cols" style="grid-template-columns: 720px 1fr; gap: 40px;">
<div>

![w:720](graficos/saga-hold.svg)

</div>
<div>

Cada passo é **uma transação local**, com Outbox e Inbox.

O **hold** bloqueia o valor antes do aceite: liquidar vira uma mudança local no SPI. A todo instante:

<p class="tese">reservas + valor bloqueado = total inicial</p>

<p class="nota" style="margin-top: 22px;">Recusa ou prazo vencido: o SPI marca REJECTED, o hold volta à reserva do Carcará e Ana recebe o valor de volta (REFUNDED).</p>

</div>
</div>

<!-- Deivison (35 s): Esta é a mudança principal. O Carcará debita a Ana e grava a ordem na Outbox, na mesma transação. O SPI bloqueia o valor na reserva do Carcará, o hold, e pede o aceite ao Gavião. Com o valor bloqueado, o aceite não falha por falta de saldo, e liquidar vira uma mudança local no SPI. Se o Gavião recusa ou passa o prazo de 10 segundos, o valor volta para a Ana. -->

<!-- Apoio: o prazo de aceite é gravado e comparado no banco do SPI, então o relógio dos containers não importa; uma varredura a cada segundo devolve o que venceu. A Carla só recebe depois da liquidação. -->

---

<!-- _header: '**Deivison** ADR-0009 e ADR-0010' -->

## O C3 falhou primeiro

Dois gargalos, achados sob carga com trace e `pg_stat_activity`.

![w:1136 centro](graficos/c3-p99-antes-depois.svg)

<!-- Deivison (20 s): A primeira medição do C3 falhou: p99 de 27 segundos, para uma meta de 2. Os testes passavam; o gargalo só apareceu sob carga, com trace e pg_stat_activity. Tiramos o pg_notify da Outbox e dividimos a reserva em 16 partes, e o p99 caiu para 0,234 segundo. -->

<!-- Apoio: o pg_notify na transação da Outbox segurava um lock global do banco até o fsync; com o relay por polling, 1.576 → 6.535 commits/s (benchmark do ADR-0009). Uma linha de reserva por banco era disputada por todo pagamento; com a reserva em 16 partes, p99 de 197 → 19,4 ms (benchmark do ADR-0010). -->

---

<!-- _header: '**Deivison**' -->

## C3: mesma mediana, cauda maior

As duas medições passam na meta de 2 s; a causa da cauda maior não foi isolada.

![w:1136 centro](graficos/c3-percentis.svg)

<!-- Deivison (25 s): A versão final mediu 0,954 segundo, mais que os 0,234 de outubro. Mas a mediana é a mesma, 211 milissegundos no cliente: só a cauda cresceu. Entre as duas medições mudaram o Compose e o ambiente; a causa não foi isolada, e as duas passam no C3. Passo para o Giancarlo. -->

<!-- Apoio: entre outubro e novembro mudaram o Compose (redes segmentadas e containers endurecidos) e o ambiente (oito containers de outros projetos no mesmo Docker). O p90 no cliente também é o mesmo (213 e 214 ms). Cresceram o p99 no servidor (0,234 → 0,954 s) e o p99 da criação do Pix (45,7 → 96,3 ms). Vale a medição de novembro. Fonte: docs/resultados/README.md. -->

---

<!-- _header: '**Giancarlo**' -->

## Idempotência ponta a ponta

O Kafka entrega **pelo menos uma vez**: repetição é normal. Quatro barreiras, na ordem em que o pagamento passa:

<ol class="passos">
<li><b>Idempotency-Key</b>repetir o <code>POST</code> devolve o mesmo pagamento, sem novo débito</li>
<li><b>EndToEndId</b>chave da mensagem; no SPI, a transferência repetida não entra (<code>ON CONFLICT</code>)</li>
<li><b>Inbox</b>id da mensagem gravado na mesma transação do efeito</li>
<li><b>Guarda de estado</b>linha travada (<code>FOR UPDATE</code>): só a transição válida é aplicada</li>
</ol>

<div class="numeros">
<div class="numero"><b>12.000</b><span>reenvios no teste do C2</span></div>
<div class="numero azul"><b>0</b><span>liquidações em dobro</span></div>
<div class="numero azul"><b>0</b><span>mensagens na DLQ</span></div>
</div>

<p class="nota">No C2: 10.000 reenvios da ordem já liquidada (5.000 com o mesmo id de mensagem e 5.000 com ids novos) e mais 2.000 em corrida com a original.</p>

<!-- Giancarlo (50 s): O Kafka entrega pelo menos uma vez, então repetição é o normal, não a exceção. São quatro barreiras. Na API, a Idempotency-Key: repetir o POST devolve o mesmo pagamento, sem novo débito. O EndToEndId é a chave da mensagem e da transferência no SPI. A Inbox grava o id da mensagem na mesma transação do efeito. E a guarda de estado só aplica a transição válida. No C2, reenviamos a mesma ordem dez mil vezes: metade com o mesmo id de mensagem, que a Inbox segura, e metade com ids novos, que só a guarda de estado segura; mais duas mil em corrida com o original. Zero liquidações em dobro. -->

---

<!-- _header: '**Giancarlo** ADR-0002 e ADR-0009' -->

## Outbox, relay, retry e DLQ

<ol class="passos">
<li><b>Transactional Outbox</b>débito e mensagem na mesma transação: nunca divergem</li>
<li><b>Relay</b>publica em ordem, com produtor idempotente e <code>acks=all</code>; só então marca como publicada</li>
<li><b>Redpanda</b>12 partições por tópico, um worker por partição</li>
<li><b>Consumidor</b>retry sem limite (100&nbsp;ms a 5&nbsp;s) no erro transitório; DLQ só para erro permanente</li>
</ol>

<p class="nota">Uma mensagem presa em retry trava só a própria partição; as outras seguem.</p>

<p class="tese">Numa fila que move dinheiro, travar e alertar é melhor que descartar.</p>

<div class="numeros fim">
<div class="numero"><b>1.200 de 1.200</b><span>pagamentos liquidados com o SPI derrubado sob carga</span></div>
</div>

<!-- Giancarlo (50 s): A Outbox resolve a primeira linha do problema: o débito e a mensagem são gravados na mesma transação, então nunca divergem. O relay publica em ordem, um lote por vez, com produtor idempotente e acks igual a all, e só então marca como publicada. Cada tópico tem doze partições, com um worker por partição: uma mensagem presa em retry trava só a própria partição. E aqui mudamos em relação ao P02: lá, depois de N tentativas, a mensagem ia para a DLQ, e uma queda longa mandaria ordens de dinheiro para lá. Agora o retry é sem limite, e a DLQ fica para erro permanente. A queda só atrasa. -->

---

<!-- _header: '**Giancarlo** ADR-0005' -->

## Auditor de invariantes

Fora dos bancos, só lê as APIs, por mTLS. É o **juiz de todo teste**: sete invariantes.

<div class="cols">
<div>

### Sempre, inclusive sob carga

- reservas + bloqueado = total inicial
- nenhuma liquidação em dobro
- razão de cada banco = saldos dos clientes

</div>
<div>

### Em repouso

- soma global conservada
- cada banco lastreado pela reserva
- todo pagamento em estado final
- SPI e bancos conciliados

</div>
</div>

<div class="cols fim" style="grid-template-columns: 1fr 1fr; align-items: end;">
<div class="numero"><b>150.000.000</b><span>centavos no fim de cada cenário de 30/11: o total inicial</span></div>
<p class="nota"><strong>Repouso provado, não suposto:</strong> duas leituras idênticas, com pelo menos 1 s entre elas. Em outubro, o PC travou no meio de transações e voltou com os invariantes OK.</p>
</div>

<!-- Giancarlo (45 s): O auditor é o juiz de todo teste. Ele fica fora dos bancos e só lê as APIs, por mTLS. São sete invariantes. Três valem sempre, mesmo sob carga: reservas mais valor bloqueado igual ao total inicial, nenhuma liquidação em dobro, e o razão de cada banco batendo com os saldos. As outras quatro valem em repouso, e o repouso é provado, não suposto: duas leituras idênticas, com pelo menos um segundo entre elas. Sem isso, o auditor daria falso alarme ou, pior, falso aprovado. Em 30 de novembro, todo cenário fechou com os mesmos 150 milhões de centavos do início. -->

---

<!-- _header: '**Giancarlo** ADR-0013' -->

## Caos sob carga

Seis falhas sob carga, sem intervenção humana. Auditor OK no fim de todas.

![w:1136 centro](graficos/caos-estados-finais.svg)

<!-- Giancarlo (50 s): Aqui estão as seis falhas que injetamos, todas sob carga e sem intervenção humana. Cada barra é o destino de todo pagamento aceito no cenário: azul é liquidado, ocre é devolvido ao pagador. Nenhum ficou pendente. No C4, o Gavião foi desconectado da rede por 20 segundos, e os 1.095 pagamentos afetados chegaram a um estado final 3,6 segundos depois da reconexão, contra uma meta de 30. Os 134 devolvidos venceram o prazo de aceite com o recebedor fora: o dinheiro volta para quem pagou. O C4 desconecta o container da rede; o Toxiproxy fica no link do antifraude, que o Herlan mostra agora. -->

---

<!-- _header: '**Herlan** ADR-0003' -->

## Zero Trust na borda e entre serviços

<ol class="passos">
<li><b>Keycloak e Envoy</b>o Keycloak emite o JWT; o Envoy confere assinatura (JWKS), emissor e expiração</li>
<li><b>OPA</b>papel <code>cliente</code> e banco do token igual ao banco da rota</li>
<li><b>mTLS</b>CA própria: cada serviço só aceita o CN que pode chamá-lo</li>
</ol>

**Rede segmentada:** cada serviço só alcança o próprio banco. Containers somente leitura, sem capabilities.

**OPA fora do ar:** a borda falha fechada e responde 503.

<div class="numeros fim">
<div class="numero"><b>19/19</b><span>chamadas inválidas recusadas na borda<br>(sem token, token adulterado, <code>alg=none</code>, token de outro banco...)</span></div>
<div class="numero"><b>31/31</b><span>recusadas no mTLS<br>(sem certificado, CA estranha, CN sem permissão)</span></div>
</div>

<!-- Herlan (55 s): Na borda há duas fronteiras: quem é o usuário e quem é o serviço. O Keycloak emite o JWT, e o Envoy confere assinatura, emissor e expiração. O OPA autoriza: o papel tem de ser cliente, e o banco do token tem de ser o banco da rota. Se o OPA cair, a borda falha fechada e responde 503. Entre os serviços, mTLS com CA própria: cada serviço só aceita o CN que pode chamá-lo. E a rede é segmentada: cada serviço só alcança o próprio banco. No C6, as dezenove chamadas inválidas na borda foram recusadas, e as trinta e uma no mTLS também. Limite conhecido: o listener do gateway é HTTP no laboratório. -->

---

<!-- _header: '**Herlan** ADR-0008' -->

## DICT contra varredura de chaves

<div class="cols c64">
<div>

- **Cache-aside** no Redis (5 min), com o PostgreSQL como fonte
- **Token bucket** em Lua, atômico no Redis: um balde por **pagador** (100 fichas, 10 por segundo) e um por **PSP**
- Chave **inexistente** custa **21 fichas**; a real, 1
- Redis fora: o limite **falha aberto** e a consulta vai ao PostgreSQL

</div>
<div>

<div class="numeros coluna">
<div class="numero"><b>6ª consulta</b><span>a varredura é bloqueada: 429 com <code>Retry-After: 1</code></span></div>
<div class="numero medio"><b>200</b><span>para outro pagador, que segue consultando normalmente</span></div>
</div>

</div>
</div>

<p class="tese fim">Quem consulta chaves reais quase não gasta fichas; quem varre esgota o balde em poucas tentativas.</p>

<!-- Herlan (50 s): A varredura de chaves é um golpe real do Pix: o atacante consulta chaves em massa para levantar dados pessoais. No DICT, a consulta usa cache-aside no Redis, com o PostgreSQL como fonte. O limite é um token bucket em Lua, atômico no Redis, com um balde por pagador e um por PSP. A chave inexistente custa vinte e uma fichas; a real, uma. Quem paga chaves de verdade quase não gasta, e quem varre esgota rápido. No teste, a varredura foi bloqueada na sexta tentativa, sem afetar outro pagador. O limite saiu do gateway e foi para o DICT, porque quem consulta a chave é o PSP. -->

---

<!-- _header: '**Herlan** ADR-0007' -->

## Antifraude: circuit breaker e hedging

<div class="grande">

| Mecanismo | Como funciona |
|---|---|
| Hedging | sem resposta em 80 ms, sai uma segunda tentativa; a perdedora é cancelada |
| Circuit breaker | abre com ≥ 50% de falhas em 10 s ou 5 seguidas; tenta de novo após 5 s |
| Contingência | até R$ 1.000 aprova e marca `fraud_fallback`; acima, recusa |

</div>

<div class="numeros fim">
<div class="numero"><b>316 ms</b><span>C5: o circuit breaker abriu (meta: 5 s) e fechou 2 s depois da volta</span></div>
<div class="numero"><b>R$ 500</b><span>aprovado em contingência; R$ 2.000, recusado</span></div>
<div class="numero"><b>50 de 50</b><span>liquidados com 250 ms de latência, cada um com segunda tentativa</span></div>
</div>

<!-- Herlan (45 s): O antifraude é chamado em todo pagamento, então ele não pode derrubar o sistema. O hedging cuida da lentidão: sem resposta em 80 milissegundos, sai uma segunda tentativa em paralelo, e a perdedora é cancelada. O circuit breaker cuida da queda: abre com metade das chamadas falhando em 10 segundos, ou com cinco falhas seguidas. Aberto, entra a contingência por valor: até mil reais, aprova e marca fraud_fallback; acima, recusa. No C5, o circuit breaker abriu em 316 milissegundos, para uma meta de 5 segundos. É implementação própria, em pkg/resilience, sem biblioteca. -->

---

<!-- _header: '**Herlan** ADR-0004 e ADR-0012' -->

## DevSecOps e canary

**CI em todo PR:** testes com `-race` e Testcontainers, gosec, govulncheck, Trivy, SBOM, e o Compose inteiro com fumaça e e2e. Na `main`, a imagem sai **assinada com Cosign**.

**Canary do antifraude** (kind e Argo Rollouts): 20%, análise, 50%, análise, 100%. A análise olha a taxa de 5xx **só dos pods novos**.

![w:1136 centro](graficos/canary.svg)

<!-- Herlan (45 s): Todo PR e todo push na main passam pelo CI: testes com race detector e de integração com Testcontainers, gosec, govulncheck, Trivy no repositório e na imagem, SBOM e o Compose inteiro subindo com fumaça e e2e. Na main, a imagem sai assinada com Cosign. O canary do antifraude roda no kind com Argo Rollouts: vinte por cento, análise, cinquenta, análise, cem. A análise olha só os pods novos; misturado aos estáveis, o erro ficaria diluído. A versão com 5% de erro foi abortada sozinha em 41 segundos. Agora, a demo ao vivo, cada um com a sua parte. -->

---

<!-- _class: escuro -->
<!-- footer: 3. Demonstração ao vivo -->
<!-- _header: '**Todos**' -->

## Demo ao vivo

1. **Deivison:** um Pix do Carcará para o Gavião, com o trace no Jaeger e o painel no Grafana
2. **Giancarlo:** a mesma requisição repetida não paga duas vezes, e a queda do PSP recebedor não cria nem some com dinheiro
3. **Herlan:** a borda recusa quem não se autentica, o DICT barra a varredura e, com o antifraude fora, o circuit breaker abre e o Pix pequeno passa em contingência

<p class="nota">Roteiros em <code>scripts/demo/</code>, contra o Compose rodando no notebook.</p>

<!-- Todos (2 min, cerca de 40 s cada): scripts/demo/1-pagamento.sh (Deivison), 2-idempotencia-e-queda.sh (Giancarlo) e 3-seguranca-e-degradacao.sh (Herlan). A sala não tem internet: antes da aula, subir o Compose no notebook e conferir que todas as imagens já estão baixadas, inclusive a do curl usada no roteiro 3. Depois da demo, o Deivison volta para os resultados. -->

---

<!-- footer: 4. Resultados e métricas -->
<!-- _header: '**Deivison**' -->

## Os sete critérios passaram

<div class="placar">

| | Critério | Meta | Medido em 30/11/2026 | |
|---|---|---|---|---|
| C1 | Conservação | soma dos saldos intacta em todo cenário | 7 invariantes OK em todos | <span class="ok">passou</span> |
| C2 | Idempotência | 0 duplicatas em 10.000 reenvios | 0 em 12.000 | <span class="ok">passou</span> |
| C3 | Desempenho | p99 ≤ 2 s a 300 Pix/s por 10 min | 0,954 s, com 0 erros | <span class="ok">passou</span> |
| C4 | Resiliência | afetados em estado final ≤ 30 s | 3,6 s | <span class="ok">passou</span> |
| C5 | Degradação | circuit breaker aberto ≤ 5 s | 316 ms | <span class="ok">passou</span> |
| C6 | Segurança | 100% das chamadas inválidas recusadas | 19/19 e 31/31 | <span class="ok">passou</span> |
| C7 | Deployment | canary com defeito volta sozinho | abortado em 41,3 s | <span class="ok">passou</span> |

</div>

<p class="fonte">Ryzen 9 9900X, 32 GB, tudo local: Compose para C1 a C6, kind para o C7. Saídas completas, com commit e comando, em <code>docs/resultados/</code>.</p>

<!-- Deivison (20 s): Os sete critérios passaram, medidos em 30 de novembro num Ryzen 9 com 32 GB, tudo local: a soma dos saldos intacta em todos os cenários, zero duplicatas em doze mil reenvios e p99 de 0,954 segundo no C3. -->

<!-- Apoio: num notebook, fumaça, e2e e caos também passaram; o C3 não (p99 de 3,4 s), porque o SSD perdeu velocidade de escrita depois de ~66 GB gravados (docs/resultados/README.md). -->

---

<!-- _header: '**Deivison** ADR-0014' -->

## Autoscaling numa máquina só

De **8 para 21** réplicas; p99 ≤ 2 s só até **~500 Pix/s**. O teto é o disco do host.

![w:1136 centro](graficos/rampa-autoscaling.svg)

<!-- Deivison (25 s): Fora dos critérios, testamos a escala no Kubernetes local. Com HPA e KEDA, as réplicas foram de 8 para 21 e o sistema aguentou mil Pix por segundo, mas o p99 dentro de 2 segundos só até uns 500. Numa máquina só, o teto é o disco. Passo para o Giancarlo. -->

<!-- Apoio: HPA por CPU e KEDA pelo lag do Kafka (SPI de 1 a 3 réplicas). Cada escala causa um pico de p99, pelo rebalanceamento dos consumidores. Cada rodada parou sozinha ao saturar (p99 > 10 s por 30 s); o histograma vai até 30 s, por isso as curvas param em 30 s. Leitura completa em docs/arquitetura/autoscaling.md. -->

---

<!-- _header: '**Giancarlo**' -->

## O sistema em duas máquinas (09/12)

A mediana quase não muda; a cauda cresce quando o Coruja sai do PC.

![w:1136 centro](graficos/distribuido.svg)

<!-- Giancarlo (35 s): Depois, em 9 de dezembro, dividimos o sistema em duas máquinas, ligadas por Wi-Fi, a 300 Pix por segundo. No S2, só o gerador de carga foi para o notebook; no S3, o banco Coruja inteiro, com Kafka e mTLS pelo Wi-Fi. A mediana quase não muda, mas a cauda cresce no S3: cada Pix com o Coruja atravessa a rede várias vezes. Zero erros e auditor OK em todos. -->

<!-- Apoio: medição exploratória, fora dos critérios, 3 min por cenário. S3 é o psp-c e o Postgres dele no notebook; o resto fica no PC. Os relógios das duas máquinas diferem ~58 ms, então valem o p99 geral e o do cliente, não a divisão por sentido. Economia contra desempenho em S2 é ruído do Wi-Fi. Mediana no servidor de 36 a 52 ms em todos os cenários. Método e tabela completa em docs/resultados/distribuido/README.md. -->

---

<!-- _header: '**Giancarlo**' -->

## Uma partição de verdade, sem planejar

Durante um S3, o notebook trocou de rede Wi-Fi e ficou **23 min fora**. O prazo de aceite fez o trabalho dele.

<div class="numeros">
<div class="numero"><b>4.206</b><span>Pix devolvidos ao pagador pelo prazo de aceite</span></div>
<div class="numero"><b>102.893</b><span>transferências reconciliadas quando o Coruja voltou</span></div>
<div class="numero azul"><b>7/7</b><span>invariantes OK: nada em dobro, dinheiro conservado</span></div>
</div>

<p class="nota" style="margin-top: 36px;"><strong>Pela internet, com Tailscale:</strong> notebook no 4G do celular, PC em casa, relay em São Paulo. Ping médio de 172 ms, criação com p99 de 265 ms, 0 erros a 20 Pix/s.</p>

<!-- Giancarlo (30 s): E veio uma falha de rede de verdade, sem planejar: durante um S3, o notebook trocou de rede Wi-Fi e ficou 23 minutos fora. O prazo de aceite fez o trabalho dele, e 4.206 Pix voltaram para quem pagou. Quando o notebook voltou, o Coruja reprocessou o que estava pendente, e o auditor deu os sete invariantes OK, com 102.893 transferências reconciliadas. -->

<!-- Apoio: pelo Tailscale, a criação teve p50 de 171 ms. Fonte: docs/resultados/distribuido/README.md. -->

---

<!-- footer: 5. Lições aprendidas -->
<!-- _header: '**Todos**' -->

## Lições aprendidas

<div class="cols c3">
<div>

### Deivison

Medir antes de acreditar. Os testes passavam e o C3 falhou; o gargalo só apareceu com trace e `pg_stat_activity` sob carga.

</div>
<div>

### Giancarlo

Numa fila que move dinheiro, travar é melhor que descartar, e o auditor só pode aprovar um repouso que provou.

</div>
<div>

### Herlan

Health check não é identidade. O Envoy manteve um endereço que passou a ser de outro banco; o mTLS recusou, e a correção foi tirar do cluster o host que sai do DNS.

</div>
</div>

<!-- Todos (35 s, cerca de 10 s cada). Rascunho: cada um ajusta a própria lição com as suas palavras antes da apresentação. -->

---

<!-- _class: escuro -->
<!-- _paginate: false -->
<!-- _footer: '' -->
<!-- _header: '' -->

## Perguntas?

<p class="verdade" style="font-size: 32px; color: #ffffff; margin-bottom: 40px;">No fim de cada teste, a soma dos saldos é a mesma do começo: 150.000.000 centavos.</p>

**github.com/Deivison-Costaa/urubu-do-pix**

<!-- Perguntas prováveis: por que não 2PC; por que o p99 de novembro é maior que o de outubro (a mediana é a mesma, a cauda cresceu, causa não isolada); o que acontece se o Redpanda cair (para tudo, limite conhecido); quanto do código é de IA (protótipo, ADR-0006 e registro); por que o C3 não passou no notebook (disco, ver o Apoio do slide dos sete critérios). -->
