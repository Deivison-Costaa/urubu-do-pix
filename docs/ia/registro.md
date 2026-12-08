# Registro de uso de IA

Este arquivo é a base da seção "Ferramentas de IA utilizadas" do README, exigida pelo enunciado. Cada integrante registra aqui o próprio uso, no momento em que acontece: anotar na hora é bem mais fácil do que reconstruir tudo em dezembro.

## Como registrar

Uma entrada por tarefa, da mais recente para a mais antiga:

```markdown
### AAAA-MM-DD: título curto
- **Integrante:**
- **Ferramenta e modelo:**
- **Parte do trabalho:** código, revisão, documentação, testes, análise ou redação
- **Contexto fornecido:** o que foi passado à ferramenta (arquivos, instruções, restrições)
- **Resultado:** o que foi aceito, o que precisou ser corrigido e o que foi descartado, e por quê
```

## Entradas

### 2026-11-30: preparação do Projeto 03
- **Integrante:** Deivison Costa (pedido e verificação); cada integrante revisa e envia a parte da própria frente
- **Ferramenta e modelo:** Claude Code, modelo Claude Opus 5.5, executando um plano escrito antes, com um registro de decisões a cada tarefa
- **Parte do trabalho:** união do protótipo de outubro com o P02 (dependências, lint, teste de fumaça, gateway com OPA e mTLS e o endurecimento do P02, Compose segmentado e endurecido, CI unificado, roteiros da demonstração), medições (Compose, canary no kind e um segundo hardware, o notebook), documentação (ADRs renumerados com as revisões, C4, arquitetura, resultados, plano de testes, este registro e o README), os slides da apresentação, com as notas de cada um, e a divisão em commits por frente: o mapa dos commits, a montagem verificada do repositório de preparação, o roteiro de envio de cada integrante e um material de estudo
- **Contexto fornecido:** o enunciado do Projeto 03, o protótipo, o P02 e um desenho (o que fazer e por quê) com um plano de 18 tarefas, escritos antes. Regras: o código Go do protótipo fica igual, salvo exceções listadas; uma coisa pesada por vez neste PC (Compose, kind e Testcontainers nunca juntos); ninguém commita em nome de outro; nada sai do PC sem confirmação do Deivison
- **Resultado:**
  - Aceito: a árvore final, com C1 a C7 aprovados nas medições de 30/11/2026 no PC de referência ([resultados](../resultados/README.md)).
  - Corrigido ao medir: a primeira rodada do C3 teve 89 erros 503. PSPs recriados com o gateway no ar trocavam de IP, e o Envoy mantinha o IP antigo, que passava a ser de outro PSP. O caso foi reproduzido por um roteiro antes e depois da correção (`ignore_health_on_host_removal`), e a medição refeita deu 0 erros ([ADR-0003](../adr/0003-zero-trust-borda-e-rede.md)).
  - Corrigido ao unir: o lint do P02 acusou 4 pontos no código do protótipo; o Dockerfile compilava com uma versão do Go com vulnerabilidade conhecida; os testes de integração falhavam porque o cluster kind de outubro tinha voltado sozinho com o Docker e ocupava os recursos de E/S assíncrona do kernel (os nós foram parados).
  - Encontrado e documentado, sem mudança de código: no notebook, fumaça, e2e e caos passaram, e o C3 não (p99 de 3,4 s e 6,9 s). Com amostras do disco a cada 5 s, a causa apareceu: depois de ~66 GB gravados, o disco perde velocidade de escrita, e o SPI, que faz um fsync por mensagem, fica três vezes mais lento ([resultado](../resultados/c3-carga-notebook-2026-11.txt)).
  - Erros da própria IA, pegos na revisão do texto: justificativas sem fonte em rascunhos de ADR (ficaram só fatos medidos ou escritos no código), datas e prazos errados no ADR-0006, o papel do Toxiproxy descrito errado e uma afirmação sobre as condições do canary de outubro que não podia ser verificada.
  - Divisão em commits: 56 commits de código em 7 rodadas, pela divisão do slide final do P02 (Deivison 21, Giancarlo 17, Herlan 18). Cada commit compila e passa nos testes com `-race` sozinho, os testes de integração passaram no último commit de cada rodada, e a árvore do último commit é igual a esta. Os cortes que não compilavam sozinhos foram juntados com o vizinho do mesmo dono. O envio foi simulado: as 7 rodadas com três identidades de teste e um remoto local, conferindo o autor de cada commit e a árvore final.
  - Encontrado ao montar: um teste de integração do relay (`TestRelayStopsCleanly`) falhava de vez em quando. Um teste diagnóstico mostrou a causa: o pgxpool destrói numa goroutine a conexão de uma consulta cortada pelo cancelamento, e ela ainda conta como emprestada por alguns milissegundos. O teste passou a esperar a contagem zerar. E o ADR-0009 dizia que só podia haver um relay por banco, ao contrário do código, que usa um *advisory lock* por lote: o texto foi corrigido.
  - Verificação: testes com `-race` e de integração (Testcontainers) verdes, golangci-lint e actionlint sem apontamentos, govulncheck e Trivy sem vulnerabilidade alta corrigível, 16 diagramas Mermaid renderizados sem erro, todos os links relativos dos documentos conferidos e o PDF dos slides conferido slide a slide (18 páginas, sem texto cortado). As lições dos slides de Giancarlo e Herlan são rascunhos, para cada um ajustar.
  - Revisão pela equipe (cada integrante registra a sua):
    - **Deivison Costa** (liquidação, observabilidade e coordenação): a IA serviu para escrever o código e os testes e para o debugging. Na minha frente, o debugging do C3 no notebook mostrou, com amostras do disco a cada 5 s, que o SPI fica três vezes mais lento quando o disco perde velocidade de escrita, por causa do fsync por mensagem. Na coordenação, a IA montou a divisão em commits por frente, e eu conferi cada rodada de envio contra o repositório de preparação.
    - **Giancarlo Silveira Cavalcante** (bancos, mensageria e qualidade): a IA serviu para revisar e unir ao P02 o código da frente (PSP, Outbox e Inbox, consumidor com retry e DLQ, auditor) e para escrever os testes contra o ambiente no ar: o kit de testes (`tests/testkit`), os e2e de pagamento, idempotência, auditor e segurança, o caos com Toxiproxy e o teste de fumaça. Também escreveu o ADR-0013, o plano de testes, a página de resultados e o roteiro da demonstração de idempotência e queda. Na minha frente, três coisas foram achadas e corrigidas na revisão: o `TestRelayStopsCleanly` falhava de vez em quando porque o pgxpool ainda conta como emprestada, por alguns milissegundos, a conexão de uma consulta cortada pelo cancelamento (o teste passou a esperar a contagem zerar); o ADR-0009 dizia que só podia haver um relay por banco, ao contrário do código, que usa um *advisory lock* por lote; e a IA descreveu errado o papel do Toxiproxy, já que o C4 é feito desconectando o container da rede e o Toxiproxy fica nos links do antifraude e do DICT. Segue pendente, anotada no ADR-0013, a diferença entre o `-timeout 40m` do `make chaos` e o `-timeout 30m` documentado em `tests/chaos/doc.go`.
    - **Herlan Alef de Lima Nascimento** (borda, segurança e entrega): *a preencher*

### 2026-11-13: revisão dos slides da apresentação do Projeto 02
- **Integrante:** Deivison Costa
- **Ferramenta e modelo:** Claude Code, modelo Claude Fable 5.2
- **Parte do trabalho:** redação (slides da apresentação)
- **Contexto fornecido:** os slides do Projeto 02, a documentação do repositório e o pedido de deixar o slide do problema mais elaborado e as metas dos critérios em palavras simples
- **Resultado:**
  - Aceito: o slide 2 passou a usar um exemplo concreto (Ana, do Alfa, envia R$ 100 para Carla, do Beta) com três falhas possíveis, cada uma resolvida por uma decisão mostrada adiante (Outbox, idempotência, prazo de aceite e estorno); no slide 3, as metas foram reescritas em linguagem simples, com os mesmos números da proposta.
  - Corrigido: o título do slide 3 perdeu o trecho "(proposta aprovada)", por decisão do integrante.
  - Descartado, por decisão do integrante: o slide da demonstração (a demo é feita ao vivo, sem slide de apoio) e a indicação de tempo no topo de cada slide.
  - Descartado, a pedido do Herlan: a linha sobre o Projeto 03 no slide 9 (Zero Trust na borda), porque os próximos passos já estão no slide final.
  - Verificação: PDF regerado com o Marp e conferido slide a slide (16 páginas, sem texto cortado).

### 2026-11-04: código-base e documentação do Projeto 02
- **Integrante:** Deivison Costa (pedido e verificação); cada integrante revisou e enviou a parte da própria frente
- **Ferramenta e modelo:** Claude Code, modelo Claude Opus 5.5
- **Parte do trabalho:** código (plataforma comum, tipos de domínio, esqueletos dos cinco serviços), testes unitários, Docker Compose, Envoy, esquemas SQL, pipeline de CI, Dependabot, diagramas C4, ADRs 0001 a 0005, stack, padrões, plano de testes, divisão de responsabilidades e roteiro da apresentação
- **Contexto fornecido:** enunciado, proposta do Projeto 01 e o pedido de fazer tudo o que a entrega exige. Restrições: testes escritos antes da implementação, valores monetários só em inteiros, versões de imagens e actions fixadas, imagens distroless, credenciais fora do repositório, Conventional Commits
- **Resultado:**
  - Aceito: a estrutura do repositório, a plataforma comum, os ADRs e a topologia de tópicos (uma caixa de entrada por participante, como no SPI real).
  - Corrigido durante a verificação: a recuperação de pânico ficava fora da instrumentação e as respostas 500 não entravam nas métricas; o teste de segmentação de rede passava nos dois casos (rede certa e errada) e foi trocado por `pg_isready` com controle positivo; a porta do gateway virou variável porque a 8080 estava ocupada na máquina de desenvolvimento; ajuste de indentação no YAML do Envoy.
  - Corrigido depois de uma revisão de código feita por um segundo agente do Claude Code: o encerramento gracioso cancelava as requisições em andamento (o contexto delas herdava o cancelamento do sinal; agora usa `context.WithoutCancel`, com teste); a interface administrativa do Envoy estava acessível aos PSPs pela rede (agora só no loopback, com um listener à parte só para as métricas); o gateway não tinha healthcheck, o que deixava o teste de fumaça sujeito a corrida no CI; e o CI podia cancelar a publicação na `main` entre o push e a assinatura da imagem. Uma suspeita da revisão (desvio do bloqueio de `/metrics` com caminho codificado) foi testada e não se confirmou.
  - Mudança de desenho em relação à proposta: na proposta, o SPI liquidava e depois devolvia se o recebedor recusasse. No ADR-0001 o SPI pede o aceite antes de liquidar, como no Pix real, e a compensação vira estorno no pagador.
  - Verificação: testes com `-race` (cobertura de 81% a 100% por pacote), golangci-lint sem apontamentos, govulncheck e Trivy sem vulnerabilidades altas, ambiente completo subindo com todos os healthchecks e teste de fumaça passando.
  - Revisão de cada frente pela equipe (cada integrante registra a sua):
    - **Deivison Costa** (liquidação, observabilidade e coordenação): a IA serviu para discutir a ideia do projeto, gerar e revisar o código.
    - **Giancarlo Silveira Cavalcante** (bancos, mensageria e qualidade): a IA serviu para gerar e revisar o código da frente (geração e validação do EndToEndId com testes, esqueleto do PSP com esquema de contas, lançamentos imutáveis, Outbox e Inbox, tópicos do Redpanda com DLQ, esqueleto do auditor, Prometheus e Grafana e teste de fumaça) e para redigir o ADR-0002 (mensageria), o ADR-0005 (auditor de invariantes) e o plano de testes. O teste de fumaça foi corrigido na verificação (a segmentação de rede passou a usar `pg_isready` com controle positivo) e na revisão por um segundo agente (a falta de healthcheck no gateway deixava o teste sujeito a corrida no CI).
    - **Herlan Alef de Lima Nascimento** (borda, segurança e entrega): *a preencher*

### 2026-10-10: autoscaling horizontal no Kubernetes (branch `experimento/autoscaling-wip`)
- **Integrante:** Deivison Costa
- **Ferramenta e modelo:** Claude Code. Claude Opus 5.5 como orquestrador; agentes Claude Sonnet 5.5 para o relay da outbox com várias réplicas, o port do sistema para Kubernetes (kind) e o autoscaling com os testes de rampa.
- **Parte do trabalho:** código (cliente HTTP, relay, HOLD do SPI, partições configuráveis), manifestos Kubernetes, scripts de carga, medições e documentação.
- **Contexto fornecido:** o pedido de subir instâncias conforme o tráfego e testar até alguns milhares de Pix/s nesta máquina, acompanhando o uso do PC.
- **Resultado:**
  - Aceito: autoscaling funcionando (HPA por CPU, KEDA pelo lag do Kafka), dinheiro conservado em todas as rodadas (auditor OK), e duas correções que só apareceram sob escala: réplicas novas não recebiam tráfego por causa de conexões persistentes, e o HOLD do SPI caía no caminho lento com muitas conexões.
  - Resultado honesto: o teto com p99 ≤ 2 s ficou em ~500 a 700 Pix/s, limitado pelo disco e pela memória da máquina; a meta de 3.000 Pix/s não foi alcançada.
  - Incidentes: o PC travou duas vezes (reset forçado sem tela azul), uma delas só ao ligar o Docker com os clusters kind subindo juntos; o restart automático dos nós foi desligado. O orquestrador refez de forma independente os testes de integração do SPI antes de aceitar a mudança no HOLD.
  - Nota do Projeto 03: o P02 foi refeito no notebook, sem este código, porque o PC onde ele estava ficou inacessível em novembro. No P03, o protótipo foi revisado, unido ao P02 e dividido em commits por frente, e cada integrante envia a sua parte ([ADR-0006](../adr/0006-mudanca-de-rumo-prototipo.md)). O que segue "a preencher" abaixo é a revisão de cada integrante.
  - Revisão pela equipe (cada integrante registra a sua):
    - **Deivison Costa** (liquidação, observabilidade e coordenação): a IA serviu para escrever o código (HOLD do SPI, partições configuráveis e manifestos do Kubernetes), os testes de rampa e para o debugging das duas falhas que só apareceram sob escala: as réplicas novas sem tráfego por causa das conexões persistentes e o HOLD do SPI no caminho lento com muitas conexões. A meta de 3.000 Pix/s não foi alcançada: o teto medido nesta máquina ficou em ~500 a 700 Pix/s.
    - **Giancarlo Silveira Cavalcante** (bancos, mensageria e qualidade): a IA serviu para escrever o relay da outbox com várias réplicas (um *advisory lock* por lote, com o `TestMultipleRelaysPreserveGlobalOrder` para provar que a ordem se mantém) e os testes dele. O auditor, da minha frente, foi o juiz das rampas: as sete invariantes fecharam OK em todas as rodadas. O limite desse desenho está no ADR-0009: com o lock, mais réplicas do relay não publicam mais rápido, só substituem uma réplica que caiu.
    - **Herlan Alef de Lima Nascimento** (borda, segurança e entrega): *a preencher*

### 2026-10-09: experimento com agentes Claude 5.5 (branch `experimento/agentes-5.5`)
- **Integrante:** Deivison Costa
- **Ferramenta e modelo:** Claude Code. Claude Opus 5.5 como orquestrador; 21 agentes executores: 15 Claude Sonnet 5.5 (bibliotecas de plataforma, mensageria, outbox, resiliência, borda Zero Trust, Compose, PSP, SPI, DICT, auditor, testes e2e e de caos, documentação C4/ADRs, as duas correções de desempenho e o canary) e 6 Claude Haiku 5.5 (gerador de certificados, observabilidade, scripts k6, pipeline de CI, antifraude e atualização de documentos).
- **Parte do trabalho:** código, testes, infraestrutura, CI e documentação de arquitetura do protótipo inteiro.
- **Contexto fornecido:** a proposta do Projeto 01 e o pedido de construir o sistema em Go, localmente, com um "exército" de agentes, para testar a capacidade dos modelos. O orquestrador escreveu primeiro os contratos (`pkg/contracts` e `docs/arquitetura/contratos.md`: fluxos, máquinas de estado, tópicos, portas, variáveis, métricas). Cada agente recebeu uma área de arquivos exclusiva, a proibição de mexer no `go.mod` e em áreas alheias, e critérios de verificação obrigatórios (testes com `-race`, Testcontainers, validação real dos arquivos de configuração).
- **Resultado:**
  - Aceito: o sistema completo sobe com `make up` e atende C1 a C6 com números medidos (ver "Resultados medidos" no README). A suíte e2e e a de caos passaram na primeira execução contra o ambiente integrado.
  - Corrigido pelos próprios agentes: o agente da borda achou um problema de integração (com HTTP/2 e `:scheme: http`, o Go não expunha o certificado do gateway ao PSP); o agente do auditor achou uma regra contraditória no contrato do orquestrador; o agente do sharding achou que o desenho do orquestrador gerava deadlocks (72 em 600 ordens: no READ COMMITTED, um `UPDATE` que espera um lock e descarta a linha mantém o lock) e o corrigiu com `SKIP LOCKED` + `SAVEPOINT`.
  - Corrigido depois de medir: a primeira medição do C3 falhou (p99 fim a fim de 27 s). O diagnóstico com traces e `pg_stat_activity` achou o `pg_notify` da outbox e as linhas quentes de reserva; depois das correções, p99 de 0,234 s (ADR-0009 e ADR-0010).
  - Incidentes: um contêiner de teste esquecido por um agente; o PC travou uma vez com tudo rodando junto (Compose, Testcontainers, cluster kind e uma atualização de jogo no mesmo disco), e o sistema voltou do reboot forçado com todos os invariantes OK.
  - Descartado ou pendente: nada foi publicado nem enviado ao GitHub. O código está no branch local e precisa de revisão da equipe antes de qualquer uso; a divisão de autoria por integrante (exigida pela avaliação individual) não se aplica a este experimento.
  - Nota do Projeto 03: o P02 foi refeito no notebook, sem este código, porque o PC onde ele estava ficou inacessível em novembro. No P03, o protótipo foi revisado, unido ao P02 e dividido em commits por frente, e cada integrante envia a sua parte ([ADR-0006](../adr/0006-mudanca-de-rumo-prototipo.md)). O que segue "a preencher" abaixo é a revisão de cada integrante.
  - Revisão pela equipe (cada integrante registra a sua):
    - **Deivison Costa** (liquidação, observabilidade e coordenação): a IA serviu para escrever o código e os testes do protótipo e para o debugging da liquidação: os deadlocks nas contas de reserva particionadas (72 em 600 ordens), corrigidos com `SKIP LOCKED` + `SAVEPOINT`, e o p99 de 27 s na primeira medição do C3, que os traces e o `pg_stat_activity` levaram ao `pg_notify` da outbox e às linhas quentes de reserva (p99 de 0,234 s depois das correções).
    - **Giancarlo Silveira Cavalcante** (bancos, mensageria e qualidade): a IA serviu para escrever o código e os testes da minha frente no protótipo (Outbox e Inbox, produtor e consumidor Kafka com retry e DLQ, API do PSP, auditor e as suítes e2e e de caos). O agente do auditor achou uma regra contraditória no contrato do orquestrador. O p99 de 27 s da primeira medição do C3 foi, em parte, culpa da minha frente: o `pg_notify` da outbox pegava um lock global do banco em cada commit e serializava os commits (1.576 commits/s). A outbox passou a fazer só o `INSERT`, com polling adaptativo no relay, e o benchmark foi de 1.576 para 6.535 commits/s, 4,1 vezes mais ([ADR-0009](../adr/0009-transactional-outbox-e-inbox.md)).
    - **Herlan Alef de Lima Nascimento** (borda, segurança e entrega): *a preencher*

### 2026-10-08: escolha do tema e documentação do Projeto 01
- **Integrante:** Deivison Costa
- **Ferramenta e modelo:** Claude Code, modelo Claude Opus 5.5
- **Parte do trabalho:** análise do enunciado, sugestão de temas, redação da proposta e do README inicial, criação do repositório e identificação dos usuários do GitHub dos integrantes a partir de repositórios em comum
- **Contexto fornecido:** PDF do enunciado e o pedido de ideias mais complexas que as sugestões do professor, seguindo os critérios de avaliação
- **Resultado:**
  - Aceito: o tema de pagamentos instantâneos inspirado no Pix, escolhido entre cinco sugestões. As outras quatro (bolsa de valores com motor de casamento determinístico, central de transplantes, CI/CD com cadeia de suprimentos verificável e rede de recarga de veículos elétricos) foram descartadas.
  - Corrigido: os nomes sugeridos pela IA ("SPI-Sim" e depois "SomaZero") foram trocados por "Urubu do Pix", escolhido pela equipe.
  - Revisão da proposta pela equipe: a equipe escolheu o tema do Pix entre as cinco sugestões, trocou o nome sugerido pela IA por "Urubu do Pix", leu a proposta e fez ajustes no texto antes da entrega; a proposta foi aprovada. No Projeto 02, o fluxo da liquidação mudou em relação à proposta: o SPI passou a pedir o aceite do recebedor antes de liquidar, como no Pix real ([ADR-0001](../adr/0001-saga-orquestrada-pelo-spi.md)).
