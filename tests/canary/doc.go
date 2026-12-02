// Package canary reúne os testes do critério C7: o canary do antifraude é
// promovido quando está bom e volta sozinho à versão anterior quando a taxa de
// erro passa de 1%. Eles agem sobre o cluster kind `urubu-canary` já no ar
// (bash deploy/k8s/setup.sh) usando kubectl e o plugin kubectl-argo-rollouts, e
// só compilam com a build tag canary:
//
//	go test -tags canary -count=1 -timeout 30m -v ./tests/canary/
//
// Os testes são sequenciais e deixam o Rollout Healthy na versão estável de
// referência (deploy/k8s/antifraude.yaml). Sem a tag este pacote fica vazio de
// propósito. O gerador de carga está em tests/canary/loadgen.
package canary
