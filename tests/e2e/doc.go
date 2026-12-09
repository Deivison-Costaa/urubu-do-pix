// Package e2e reúne os testes ponta a ponta do Urubu do Pix. Eles rodam contra
// o ambiente do Docker Compose já no ar (make up) e só compilam com a build tag
// e2e:
//
//	go test -tags e2e -count=1 -timeout 20m ./tests/e2e/...
//
// Sem a tag este pacote fica vazio de propósito, para que go build e go test
// ./... não exijam o ambiente.
package e2e
