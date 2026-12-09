# C4 nível 1: contexto

O Urubu do Pix simula o ecossistema Pix inteiro numa só implantação: três bancos (PSPs), o liquidante central (SPI), o diretório de chaves (DICT) e o antifraude. No Pix real esses são sistemas de organizações diferentes. Aqui todos estão neste repositório, mas continuam independentes, cada um com banco de dados e identidade (certificado) próprios. Por isso o sistema aparece como uma caixa só neste nível, e o nível 2 mostra os sistemas lá dentro como contêineres.

Quem está fora são as pessoas que pagam e recebem, a equipe que opera e audita, e as ferramentas de teste e de entrega.

```mermaid
flowchart TB
    pagador["👤 <b>Cliente pagador</b><br/><i>[Pessoa]</i><br/>Envia Pix pela API<br/>do seu banco"]
    recebedor["👤 <b>Cliente recebedor</b><br/><i>[Pessoa]</i><br/>Recebe o crédito e<br/>consulta o extrato"]
    operador["👤 <b>Equipe de operação</b><br/><i>[Pessoa]</i><br/>Acompanha métricas e traces<br/>e verifica os invariantes"]

    sistema["<b>Urubu do Pix</b><br/><i>[Sistema de software]</i><br/>Pagamentos instantâneos entre três bancos<br/>simulados (Carcará, Gavião e Coruja),<br/>liquidados em segundos sem criar<br/>nem perder nenhum centavo"]

    testes["<b>Ferramentas de teste</b><br/><i>[Sistema externo]</i><br/>k6 (carga), Toxiproxy (falhas de rede),<br/>testes e2e e de caos em Go"]
    github["<b>GitHub</b><br/><i>[Sistema externo]</i><br/>Actions (CI/CD) e GHCR<br/>(imagens assinadas)"]

    pagador -- "Login e pagamentos<br/>[HTTP/JSON + JWT]" --> sistema
    sistema -- "Credita e mostra no extrato" --> recebedor
    operador -- "Painéis, traces e relatório<br/>do auditor" --> sistema
    testes -- "Gera carga e injeta falhas" --> sistema
    github -- "Publica imagens<br/>verificadas" --> sistema

    classDef pessoa fill:#08427b,stroke:#052e56,color:#fff
    classDef sistema fill:#1168bd,stroke:#0b4884,color:#fff
    classDef externo fill:#999,stroke:#6b6b6b,color:#fff
    class pagador,recebedor,operador pessoa
    class sistema sistema
    class testes,github externo
```

## Elementos

| Elemento | Tipo | Responsabilidade |
|---|---|---|
| Cliente pagador | Pessoa | Entra no Keycloak e inicia o pagamento pela API do **seu** banco, com a chave Pix do recebedor e o valor. Há 150 usuários de teste (`cliente-{a,b,c}-001` a `050`). |
| Cliente recebedor | Pessoa | Recebe o crédito na conta do seu banco e o vê no extrato. |
| Equipe de operação | Pessoa | Acompanha latência, erros e filas no Grafana, segue um pagamento no Jaeger e roda o auditor depois de cada teste. |
| Urubu do Pix | Sistema | Autentica, resolve a chave, avalia o risco, debita, liquida e credita, mantendo a soma dos saldos. |
| Ferramentas de teste | Externo | Medem os critérios de sucesso: C3 (desempenho, k6), C4 e C5 (resiliência, Toxiproxy e Docker) e C1, C2 e C6 (testes e2e). No Compose, o caminho dos PSPs ao antifraude passa sempre pelo Toxiproxy, que só injeta falhas quando um teste pede. |
| GitHub | Externo | Executa o pipeline e guarda as imagens assinadas. |

O nível 2 abre a caixa do sistema: [c4-containers.md](c4-containers.md).
