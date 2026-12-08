// Package chaos reúne os testes de caos do Urubu do Pix: partição de rede,
// antifraude fora do ar, latência injetada e quedas de contêineres sob carga.
// Eles agem sobre o ambiente do Docker Compose já no ar (make up) e só compilam
// com a build tag chaos:
//
//	go test -tags chaos -count=1 -timeout 30m -p 1 ./tests/chaos/...
//
// Os testes são sequenciais e deixam o ambiente como o encontraram. Sem a tag
// este pacote fica vazio de propósito.
package chaos
