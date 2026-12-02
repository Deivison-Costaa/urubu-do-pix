# ADR-0012: Kubernetes local (kind) com Argo Rollouts para o canary; Docker Compose para o dia a dia

- **Status:** Aceito
- **Data:** 2026-10-08, revisado em 2026-11-30
- **Responsável:** Herlan Alef de Lima Nascimento
- **Relacionados:** [ADR-0003](0003-zero-trust-borda-e-rede.md), [ADR-0013](0013-estrategia-de-testes.md), [ADR-0014](0014-autoscaling-horizontal.md)

## Contexto

O sistema tem 21 contêineres permanentes (cinco PostgreSQL, Redpanda, Redis, Envoy, OPA, Keycloak, sete instâncias Go entre `psp-a/b/c`, `spi`, `dict`, `antifraude` e `auditor`, Jaeger, Prometheus, Grafana e Toxiproxy), mais o `certgen`, que roda uma vez, e o `k6`, opcional. Tudo precisa subir com **um comando** em máquinas de estudante e no CI. Os testes de caos derrubam contêineres (`docker kill`), reiniciam bancos, desconectam um contêiner da rede `nucleo` e injetam falhas pelo Toxiproxy.

A área de *deployment* da proposta pede **canary release** do antifraude com **rollback automático** se a taxa de erro passar de 1% (critério C7). Isso exige divisão de tráfego e análise de métrica, que o Compose não faz sozinho.

## Decisão

**1. Docker Compose** para desenvolvimento, testes, demonstração e CI (`compose.yaml`, projeto `urubu`):

- **Uma imagem para todos os serviços Go** (`deploy/docker/Dockerfile`: build em `golang:1.27.4-alpine`, execução em `gcr.io/distroless/static-debian12:nonroot`); cada serviço escolhe o binário por `entrypoint`.
- **Redes segmentadas e containers endurecidos**, vindos do Projeto 02 ([ADR-0003](0003-zero-trust-borda-e-rede.md)): `borda`, `nucleo`, `observabilidade` e uma rede interna por banco; `read_only`, `cap_drop: [ALL]` e `no-new-privileges`.
- Ordem de subida por `depends_on` com `condition: service_healthy`; healthchecks próprios (`/app/healthcheck` no `/readyz` de cada serviço, `pg_isready`, `rpk cluster health`). O `certgen` roda uma vez, sem rede, e gera a CA e os certificados mTLS.
- Portas de host só em `127.0.0.1` por padrão (`BIND_ADDR`) e todas configuráveis no `.env` (`GATEWAY_PORTA` e as demais). Bancos e Redis não têm porta de host.
- Carga num *profile* opcional (`k6`, `make load`). Atalhos no `Makefile` (`make up`, `make fumaca`, `make e2e`, `make chaos`, `make audit`).
- O job `ambiente` do CI usa o mesmo Compose ([ADR-0004](0004-pipeline-devsecops.md)).

**2. Kubernetes (kind) com Argo Rollouts** para o canary do antifraude (`deploy/k8s`, `tests/canary`, [canary.md](../arquitetura/canary.md)). Cluster `urubu-canary` de um nó, com Argo Rollouts, um Prometheus mínimo que raspa os pods e copia o rótulo `rollouts-pod-template-hash`, o antifraude como `Rollout` (5 réplicas, passos de 20% e 50% com análise) e uma `AnalysisTemplate` que aborta se a taxa de 5xx dos pods do canary passar de 1%. O mTLS continua ligado (certificados do `cmd/certgen` em Secrets). Sem service mesh, o peso do canary é o número de réplicas. Os tempos medidos estão no [canary.md](../arquitetura/canary.md).

**3. O sistema inteiro no kind** (`deploy/k8s-stack`, cluster `urubu-k8s` com 1 control-plane e 2 workers, [kubernetes.md](../arquitetura/kubernetes.md)), como base do autoscaling horizontal ([ADR-0014](0014-autoscaling-horizontal.md)). Usa os mesmos binários e a mesma imagem do Compose.

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Tudo em Kubernetes, também no dia a dia | Mais próximo de produção, mas pesado para laptops, com ciclo de feedback lento e caos de rede mais difícil de injetar. O cluster completo existe, mas fica para o canary e o autoscaling. |
| Docker Swarm ou Nomad | Pouco ganho sobre o Compose para este caso e nenhum Argo Rollouts. |
| Subir os serviços como processos locais | Sem isolamento nem como simular queda e partição; os bancos e o broker ainda precisariam de contêiner. |
| Canary só com Envoy (`weighted_clusters`), Prometheus e um script | Roda no Compose, mas não é o Argo Rollouts da proposta e a lógica de rollback seria nossa. |
| Flagger | Pede malha de serviço ou *ingress* compatível; mais peças que o Argo Rollouts para este laboratório. |

## Consequências

- **Positivas:** `make up` sobe tudo e espera os healthchecks; os cenários de caos usam o Docker e o Toxiproxy diretamente; o CI reproduz o ambiente local; o canary e o autoscaling rodam com a mesma imagem.
- **Negativas:** o Compose não é produção: uma instância por serviço, sem réplicas e sem autoscaling. O comportamento com várias instâncias (relay com várias réplicas, *advisory locks*, `SKIP LOCKED`) é coberto pelos testes de integração e pelo cluster `urubu-k8s`, não pelo Compose.
- **Peso:** o Compose e um cluster kind ao mesmo tempo travaram a máquina de medição em outubro. Roda-se uma coisa pesada por vez.
- **Limites do laboratório:** cluster de um nó para o canary; o peso do canary é aproximado pelo número de réplicas.
