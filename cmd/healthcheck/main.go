// Comando healthcheck faz um GET numa URL e sai com 0 se a resposta for 2xx,
// ou com 1 em qualquer outro caso (status diferente, timeout, conexão
// recusada, argumentos inválidos).
//
// Existe porque as imagens distroless usadas pelos serviços não têm shell nem
// curl/wget: o HEALTHCHECK do Compose chama este binário diretamente, por
// exemplo ["CMD", "/app/healthcheck", "http://localhost:9100/readyz"].
//
// Só usa a biblioteca padrão, para o binário ficar pequeno e sem dependências.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

// timeout é o tempo máximo da requisição inteira (conexão, envio e resposta).
const timeout = 2 * time.Second

func main() {
	os.Exit(run(os.Args[1:], timeout, os.Stderr))
}

// run executa a verificação e devolve o código de saída do processo. Fica
// separado de main para ser testável.
func run(args []string, timeout time.Duration, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: healthcheck <url>")
		return 1
	}
	if err := check(args[0], timeout); err != nil {
		fmt.Fprintf(stderr, "healthcheck: %v\n", err)
		return 1
	}
	return 0
}

// check faz o GET em target e devolve erro se não houver resposta 2xx dentro
// de timeout. Redirecionamentos não são seguidos: um 3xx conta como falha,
// porque um endpoint de saúde que redireciona está mal configurado.
func check(target string, timeout time.Duration) error {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid url %q: want http(s)://host[:port]/path", target)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil) //nolint:gosec // G704: alvo fixo no compose
	if err != nil {
		return err
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// A URL vem do argumento do HEALTHCHECK do próprio contêiner (configuração, não entrada de usuário).
	resp, err := client.Do(req) //nolint:gosec // G704: alvo fixo no compose
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Descarta (com limite) o corpo para a conexão ser encerrada de forma limpa.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errors.New("unexpected status " + resp.Status)
	}
	return nil
}
