// Comando auditor é o juiz do Urubu do Pix: verifica as invariantes de
// conservação, idempotência e estado final lendo os snapshots e as listas do
// SPI e dos PSPs (seção 6.5 de docs/arquitetura/contratos.md).
//
// Uso:
//
//	auditor                  modo servidor: verifica a cada AUDITOR_INTERVAL,
//	                         publica auditor_invariant_ok e serve GET /v1/report
//	auditor check [--wait=D] modo CLI: imprime o relatório em JSON e sai com
//	                         código 1 se alguma invariante falhar (ou houver erro)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/internal/auditor"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

const (
	// httpTimeout é o prazo de cada requisição às fontes. Uma página de 5000
	// itens sai em milissegundos; o prazo existe para um PSP congelado (docker
	// pause, partição de rede) não prender o auditor.
	httpTimeout = 15 * time.Second

	// checkSlack é a folga, além de --wait, que o modo CLI dá a si mesmo para
	// ler as listas e terminar.
	checkSlack = 3 * time.Minute

	usage = "usage: auditor [serve | check [--wait=<duration>]]"
)

// checkerOptions são as opções do Checker; os testes as encurtam.
var checkerOptions auditor.Options

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "check":
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			code := runCheck(ctx, os.Args[2:], os.Stdout, os.Stderr)
			stop()
			os.Exit(code)
		case "serve":
		default:
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(1)
		}
	}
	platform.Run("auditor", runServer)
}

// newChecker monta o coletor e o Checker. A configuração de TLS vem do
// ambiente (TLS_ENABLED, TLS_CA_FILE, TLS_CERT_FILE, TLS_KEY_FILE), o mesmo
// no modo servidor e no CLI: o auditor fala com cada fonte usando o próprio
// certificado e valida o certificado dela pelo host da URL.
func newChecker(app *platform.App, cfg auditor.Config) (*auditor.Checker, error) {
	col, err := auditor.NewCollector(cfg, func(serverName string) (*http.Client, error) {
		return app.HTTPClient(serverName, httpTimeout)
	})
	if err != nil {
		return nil, err
	}
	return auditor.NewChecker(col, checkerOptions), nil
}

// runServer é o modo servidor.
func runServer(ctx context.Context, app *platform.App) error {
	cfg, err := auditor.LoadConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	checker, err := newChecker(app, cfg)
	if err != nil {
		return err
	}
	srv := auditor.NewServer(checker, app.Registry, app.Logger, cfg.Interval)

	// Pronto = consegue falar com o SPI (a fonte sem a qual nada é verificável).
	app.Ops.AddReadiness("spi", checker.Collector().PingSPI)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var loop sync.WaitGroup
	loop.Go(func() { srv.Run(ctx) })

	app.Logger.Info("auditor starting", "spi", cfg.SPIURL, "psps", len(cfg.PSPs),
		"interval", cfg.Interval.String(), "page_size", cfg.PageSize)
	err = app.ServeAPI(ctx, srv.Handler(app.RequirePeers("tester")))
	cancel()
	loop.Wait()
	return err
}

// runCheck é o modo CLI. Devolve o código de saída: 0 se o relatório está ok,
// 1 se alguma invariante falhou (o relatório sai em stdout) ou se não foi
// possível auditar (a causa sai em stderr).
func runCheck(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auditor check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Duration("wait", 0, "wait up to this long for the system to become quiescent before checking")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "auditor check: unexpected argument %q\n%s\n", fs.Arg(0), usage)
		return 1
	}
	if *wait < 0 {
		fmt.Fprintf(stderr, "auditor check: invalid --wait %s: must not be negative\n", *wait)
		return 1
	}

	cfg, err := auditor.LoadConfig()
	if err != nil {
		fmt.Fprintf(stderr, "auditor check: config: %v\n", err)
		return 1
	}
	// O CLI não sobe servidor: só precisa da config comum para o cliente mTLS.
	app := &platform.App{Name: "auditor", Config: platform.LoadCommon("auditor")}
	checker, err := newChecker(app, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "auditor check: %v\n", err)
		return 1
	}

	ctx, cancel := context.WithTimeout(ctx, *wait+checkSlack)
	defer cancel()
	rep, err := checker.Check(ctx, *wait)
	if err != nil {
		fmt.Fprintf(stderr, "auditor check: %v\n", err)
		return 1
	}

	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rep); err != nil {
		fmt.Fprintf(stderr, "auditor check: write report: %v\n", err)
		return 1
	}
	if !rep.OK {
		return 1
	}
	return 0
}
