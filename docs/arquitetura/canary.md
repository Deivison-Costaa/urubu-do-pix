# Canary do antifraude com Argo Rollouts (critério C7)

Critério da proposta: **o canary do antifraude volta sozinho à versão anterior se a taxa de erro passar de 1%**. Esta página descreve a arquitetura, como reproduzir do zero e os resultados reais das execuções. O ambiente principal continua no Docker Compose (ADR 0012); o canary roda num cluster kind separado, chamado `urubu-canary`.

## 1. Versões fixadas

| Peça | Versão |
|---|---|
| kind | v0.33.0 |
| Nó do cluster | `kindest/node:v1.35.8@sha256:07b2536e...` (Kubernetes 1.35.8) |
| kubectl | v1.35.9 |
| Argo Rollouts (controlador e plugin `kubectl-argo-rollouts`) | v1.9.1 |
| Prometheus | v3.14.0 |
| Go (imagens) | golang 1.27.2-alpine, distroless `static-debian12:nonroot` |

Ficamos na linha 1.35 do Kubernetes por ser a que o Argo Rollouts v1.9.1 acompanha de perto (o kind v0.33.0 já traz a 1.37 por padrão).

## 2. Arquitetura

```mermaid
flowchart LR
    subgraph ns_urubu["namespace urubu"]
        LG["loadgen<br/>50 req/s, mTLS (psp-a)<br/>sem keep-alive"]
        SVC(["Service antifraude<br/>(todos os pods)"])
        subgraph stable["ReplicaSet estável (v1)"]
            S1["pod"] --- S2["pod"] --- S3["pod"] --- S4["pod"]
        end
        subgraph canary["ReplicaSet canary (v2)"]
            C1["pod canary"]
        end
        PROM["Prometheus<br/>raspa :9100 dos pods anotados<br/>+ rollouts_pod_template_hash"]
        AT["AnalysisTemplate<br/>erro 5xx do hash do canary < 1%"]
    end
    subgraph ns_argo["namespace argo-rollouts"]
        CTRL["Controlador<br/>Argo Rollouts"]
    end

    LG -->|"POST /v1/score"| SVC
    SVC --> S1 & S2 & S3 & S4
    SVC --> C1
    S1 & S2 & S3 & S4 & C1 -. "/metrics" .-> PROM
    CTRL -->|"cria AnalysisRun por passo"| AT
    AT -->|"PromQL a cada 20s"| PROM
    CTRL -->|"setWeight 20 -> análise -> setWeight 50 -> análise -> 100%<br/>falhou: aborta e escala o canary a 0"| canary
```

Peças (todas em `deploy/k8s/`):

- `antifraude.yaml`: o `Rollout` com 5 réplicas e os Services. Passos: `setWeight: 20`, análise, `setWeight: 50`, análise, 100%. mTLS ligado (`TLS_ENABLED=true`), com o Secret `antifraude-tls` montado em `/tls`. O pod é anotado com `prometheus.io/scrape`.
- `prometheus.yaml`: Prometheus mínimo (Deployment, ConfigMap, Role e RoleBinding restritos ao namespace). Descobre pods por `kubernetes_sd_configs`, raspa só a porta 9100 e copia o rótulo de pod `rollouts-pod-template-hash` para a série como `rollouts_pod_template_hash`.
- `analysis-template.yaml`: a métrica. A consulta divide a taxa de respostas `5..` pela taxa total de `POST /v1/score`, filtrando pelo hash do canary (`args.canary-hash`, que o Rollout preenche com `valueFrom.podTemplateHashValue: Latest`). Nunca mistura pods estáveis, que diluiriam o erro.
- `loadgen.yaml` e `tests/canary/loadgen`: gerador de carga em Go (só biblioteca padrão), imagem própria. Imprime a cada 5 s uma linha JSON com contagem por status HTTP e por `model_version`.
- `kind-config.yaml`, `kustomization.yaml`, `setup.sh`: cluster, aplicação em bloco e bootstrap.

### Regras da análise

| Parâmetro | Valor | Efeito |
|---|---|---|
| `initialDelay` / `interval` / `count` | 20 s / 20 s / 3 | primeira medição 20 s após o início; um passo de análise dura ~60 s |
| `successCondition` | `result[0] < 0.01` | taxa de erro abaixo de 1% |
| `failureCondition` | `result[0] >= 0.01` | taxa de 1% ou mais |
| `failureLimit` | 1 | tolera uma medição ruim; a segunda reprova |
| `inconclusiveLimit` | 1 | sem dados (NaN) não aprova nem reprova |
| `consecutiveErrorLimit` | 2 | Prometheus indisponível não conta como "taxa boa" |

**Caso sem dados.** Se o canary ainda não tem série (ou não recebeu tráfego na janela), a consulta devolve `NaN` (o denominador usa `or vector(NaN)` e o numerador `or vector(0)`, para nunca devolver vetor vazio). Com `NaN`, nem `successCondition` nem `failureCondition` são verdadeiras, então a medição é *inconclusiva*. Passando de 1 medição inconclusiva, a análise inteira vira *Inconclusive* e o rollout **pausa** esperando decisão humana. Foi validado direto no Prometheus: hash inexistente devolve `NaN`; hash do estável sem erros devolve `0`.

### mTLS no cluster

Mantivemos `TLS_ENABLED=true`. O `setup.sh` roda `go run ./cmd/certgen -names antifraude,psp-a` num diretório temporário, cria os Secrets `antifraude-tls` (servidor) e `loadgen-tls` (cliente, CN `psp-a`, aceito pela regra `psp-*` do `POST /v1/score`) e apaga o diretório. Nenhuma chave é versionada.

## 3. Como reproduzir do zero

Pré-requisitos no PATH: docker, go, kind, kubectl e o plugin `kubectl-argo-rollouts`. No Windows, instalamos os binários em `~/bin`:

```bash
curl -fsSL -o ~/bin/kind.exe https://github.com/kubernetes-sigs/kind/releases/download/v0.33.0/kind-windows-amd64
curl -fsSL -o ~/bin/kubectl.exe https://dl.k8s.io/release/v1.35.9/bin/windows/amd64/kubectl.exe
curl -fsSL -o ~/bin/kubectl-argo-rollouts.exe https://github.com/argoproj/argo-rollouts/releases/download/v1.9.1/kubectl-argo-rollouts-windows-amd64
```

Tudo de uma vez (cluster, imagens, Argo Rollouts, Secrets, manifestos; ~30 s com imagens em cache):

```bash
bash deploy/k8s/setup.sh
```

O script executa, em ordem:

```bash
kind create cluster --config deploy/k8s/kind-config.yaml --wait 120s
docker build -f deploy/docker/Dockerfile -t urubu-do-pix:canary .
docker build -f tests/canary/loadgen/Dockerfile -t urubu-canary-loadgen:dev .
kind load docker-image urubu-do-pix:canary urubu-canary-loadgen:dev --name urubu-canary
kubectl create namespace argo-rollouts
kubectl apply -n argo-rollouts -f https://github.com/argoproj/argo-rollouts/releases/download/v1.9.1/install.yaml
kubectl apply -f deploy/k8s/namespace.yaml
# Secrets antifraude-tls e loadgen-tls a partir do cmd/certgen (diretório temporário)
kubectl apply -k deploy/k8s
kubectl argo rollouts status antifraude -n urubu
```

A imagem usa a tag `urubu-do-pix:canary` (e não `:dev`) para não retagar a imagem do Compose em execução; o conteúdo é o mesmo `Dockerfile`.

### Cenários manuais

Acompanhe em outro terminal: `kubectl argo rollouts get rollout antifraude -n urubu --watch` e `kubectl -n urubu logs deploy/loadgen -f`. O painel gráfico sai de `kubectl argo rollouts dashboard -n urubu`.

```bash
# Canary BOM: v2 sem erro
kubectl patch rollout antifraude -n urubu --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/8/value","value":"v2"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/9/value","value":"0"}]'

# Canary RUIM: v2 com 5% de respostas 500 (volta sozinho)
kubectl patch rollout antifraude -n urubu --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/env/8/value","value":"v2"},
 {"op":"replace","path":"/spec/template/spec/containers/0/env/9/value","value":"0.05"}]'

# Voltar ao estado declarado no Git (v1 estável, Healthy)
kubectl apply -f deploy/k8s/antifraude.yaml
```

Os índices 8 e 9 são `MODEL_VERSION` e `ANTIFRAUDE_ERROR_RATE` (os dois últimos `env` do Rollout). Rollout é CRD e não aceita `kubectl set env` nem strategic merge, por isso o JSON patch.

### Teste automatizado

```bash
go test -tags canary -count=1 -timeout 30m -v ./tests/canary/
```

Roda os dois cenários em sequência via `kubectl`/`kubectl argo rollouts` (`os/exec`), mede tempos, confere pods, AnalysisRuns, Prometheus e os logs do gerador de carga, e termina com o Rollout Healthy na v1. Cada cenário começa reaplicando o manifesto do Git.

### Apagar

```bash
kind delete cluster --name urubu-canary
```

## 4. Resultados reais

Duas rodadas, as duas neste mesmo PC, com cluster de 1 nó, 5 réplicas e carga de ~50 req/s. A de novembro rodou com o Compose derrubado e é a que vale para o Projeto 03; a de outubro fica como histórico, com o detalhe de cada cenário.

### Rodada de 30/11/2026

Commit `9bd1ded` da branch `p03/alvo`. Cluster recriado do zero pelo `deploy/k8s/setup.sh` e `go test -tags canary` com os dois cenários aprovados ([log](../resultados/canary-2026-11.txt)).

| Medição | 30/11/2026 | 09/10/2026 |
|---|---|---|
| Canary bom: do patch até promovido a 100% e Healthy | 2 min 04 s | 2 min 07 s |
| Canary bom: respostas 5xx durante o rollout | 0 de 6.250 | 0 de 6.487 |
| Canary bom: AnalysisRuns | 2 `Successful` | 2 `Successful` |
| Canary ruim: do patch até o abort (sem comando humano) | 41,3 s | 41,2 s |
| Canary ruim: do patch até só restarem pods estáveis | 42,5 s | 41,3 s |
| Canary ruim: depois do abort, req/s no canary e no estável (janela de 15 s) | 0 e 49,6 | 0 e 49,9 |
| Canary ruim: dano na janela do canary | 439 respostas da v2 em 3.500, 14 delas 5xx | 340 respostas da v2 em 3.255, 21 delas 5xx |

O abort teve o mesmo motivo nas duas rodadas: `Metric "erro-5xx-canary" assessed Failed due to failed (2) > failureLimit (1)`. Em seguida o teste reaplicou o manifesto do Git, e o Rollout voltou a Healthy na v1.

### Rodada de 09/10/2026

#### Cenário 1: canary bom (v2, 0% de erro)

- **Resultado: PASS.** Promovido a 100% e Healthy em **2 min 07 s** após o patch (dois passos de análise de ~60 s mais a troca de pods).
- Duas AnalysisRuns `Successful`, `✔ 3` cada (3 medições boas). Cinco pods, todos no ReplicaSet novo, com `MODEL_VERSION=v2` e `ANTIFRAUDE_ERROR_RATE=0`.
- Carga durante o rollout: 6487 requisições, **0 respostas 5xx**, distribuição por versão v1: 4276 e v2: 2167. Foram 44 falhas de transporte (conexões em pods sendo encerrados na troca; veja limitações).

```text
Status:          ✔ Healthy
Strategy:        Canary
  Step:          4/4
  SetWeight:     100
  ActualWeight:  100
Images:          urubu-do-pix:canary (stable)
Replicas:   Desired: 5  Current: 5  Updated: 5  Ready: 5  Available: 5

├──# revision:4
│  ├──⧉ antifraude-5dfbb6db4d           ReplicaSet   ✔ Healthy      stable
│  │  ├──□ ...-rjl7v / g95nk / hbn7d / kxx9c / dcs9g   Pod  ✔ Running  ready:1/1
│  ├──α antifraude-5dfbb6db4d-4-1       AnalysisRun  ✔ Successful   ✔ 3
│  └──α antifraude-5dfbb6db4d-4-3       AnalysisRun  ✔ Successful   ✔ 3
├──# revision:3
│  └──⧉ antifraude-857d5c8fc9           ReplicaSet   • ScaledDown
```

#### Cenário 2: canary ruim (v2, 5% de respostas 500)

- **Resultado: PASS.** O Argo abortou sozinho, sem nenhum comando humano.
- **Tempo do início do rollout (patch) até o abort: 41,2 s.** Corresponde à criação do pod canary mais `initialDelay` (20 s) mais a segunda medição (20 s depois), que deu a 2ª falha e superou o `failureLimit: 1`.
- **Só pods estáveis em 41,3 s.** O canary é escalado a 0 no ato do abort (sem traffic routing não há `abortScaleDownDelaySeconds`). Esse segundo número é medido por consulta de 1 s e por isso praticamente coincide com o primeiro.
- Mensagem do Rollout: `RolloutAborted: Rollout aborted update to revision 6: Step-based analysis phase error/failed: Metric "erro-5xx-canary" assessed Failed due to failed (2) > failureLimit (1)`.
- Estado após o abort: `Degraded` (esperado: o spec ainda pede a versão ruim), `stableRS` **inalterado** (`antifraude-857d5c8fc9`), 5 pods Running, todos da v1 com erro 0.
- Prova de que o tráfego voltou 100% ao estável (medida 25 s depois do abort): Prometheus mostra **0 req/s** no hash do canary (a série nem existe mais na janela de 15 s) e **49,9 req/s** no hash estável; o gerador de carga viu nos últimos 15 s `{requests: 750, model_version: {v1: 750}, errors_5xx: 0}`.
- Dano durante a janela do canary (do patch ao abort e à limpeza): o gerador viu 340 respostas v2 de 3255 (10%), 21 delas 5xx; o canary respondia com ~1 pod de 5 (20%), com 5% de erro.

```text
Status:          ✖ Degraded
Message:         RolloutAborted: ... Metric "erro-5xx-canary" assessed Failed due to failed (2) > failureLimit (1)
Strategy:        Canary
  Step:          0/4
  SetWeight:     0
  ActualWeight:  0
Images:          urubu-do-pix:canary (stable)
Replicas:   Desired: 5  Current: 5  Updated: 0  Ready: 5  Available: 5

├──# revision:6
│  ├──⧉ antifraude-7f995b8885           ReplicaSet   • ScaledDown   canary
│  │  └──□ antifraude-7f995b8885-v5hsm  Pod          ◌ Terminating
│  └──α antifraude-7f995b8885-6-1       AnalysisRun  ✖ Failed       ✖ 2
├──# revision:5
│  ├──⧉ antifraude-857d5c8fc9           ReplicaSet   ✔ Healthy      stable
│  │  └── 5 pods Running, ready:1/1
```

Depois, o teste reaplica o manifesto do Git (v1/0): o Argo reconhece o template como o do ReplicaSet estável, volta direto sem repetir os passos e o Rollout fica **Healthy**. O cluster é deixado nesse estado.

#### Observação sobre o primeiro contato

Na primeira rodada, antes do teste automatizado, o PC reiniciou no meio de um rollout manual e o cluster voltou com uma AnalysisRun interrompida (revisão 2, com medições `✖ 1, ? 1, ⚠ 1`, que ainda aparece no histórico). Ela não faz parte dos resultados acima; o teste partiu do manifesto do Git. O cluster sobreviveu à queda do nó.

## 5. Limitações

- **Sem service mesh, o peso é o número de réplicas.** O Service `antifraude` seleciona todos os pods e o kube-proxy sorteia entre eles. Com 5 réplicas, `setWeight: 20` é 1 pod (20%), mas `setWeight: 50` vira 3 de 5 (60%, arredondamento para cima). Percentuais finos exigiriam Istio/Linkerd/NGINX (traffic routing do Argo).
- **Balanceamento por conexão, não por requisição.** O kube-proxy decide na conexão. O gerador de carga desliga o keep-alive de propósito; PSPs com conexões persistentes manteriam as conexões antigas nos pods estáveis e o canary receberia menos tráfego que o nominal.
- **Falhas de conexão na troca de pods.** Pods encerrados derrubam algumas conexões em voo (44 `transport_errors` no cenário bom). Elas não aparecem como 5xx, portanto a análise não as conta. Em produção o ideal é um `preStop` com espera e o circuit breaker do PSP (C5) absorvendo.
- **Estado `Degraded` após o abort.** O Argo desfaz o tráfego sozinho, mas o spec continua pedindo a versão ruim até alguém reverter (GitOps: `git revert`, ou `kubectl apply -f deploy/k8s/antifraude.yaml`).
- **A mesma imagem para as duas versões.** A diferença v1/v2 vem de variáveis de ambiente (`MODEL_VERSION`, `ANTIFRAUDE_ERROR_RATE`), não de imagem nova; basta para exercitar o mecanismo.
- **Amostra pequena e janela curta.** 1 pod canary a ~10 req/s dá centenas de requisições por medição; com 1% de limite, erros muito raros (bem abaixo de 1%) podem passar. A janela de 1 min do `rate()` e `count: 3` são um compromisso entre velocidade de demonstração e robustez.
- **Prometheus sem persistência** (emptyDir, retenção de 2 h) e cluster de um nó: é um ambiente de demonstração.
- A imagem `urubu-do-pix:canary` foi construída no momento do `setup.sh`; se o código do antifraude mudar, reconstrua e recarregue (`kind load docker-image`) antes de recriar pods.
