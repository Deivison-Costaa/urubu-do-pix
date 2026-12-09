//go:build chaos

package chaos

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// env e gw são compartilhados pelos testes do pacote. Os testes de caos são
// sequenciais (nenhum usa t.Parallel): cada um mexe no ambiente inteiro.
var (
	env *testkit.Env
	gw  *testkit.Client
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	env = testkit.NewEnv()
	gw = env.Gateway()

	// Falha rápido, com mensagem clara, se o ambiente não estiver no ar.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := env.Preflight(ctx, testkit.PreflightOptions{Toxiproxy: true, Docker: true})
	if err == nil {
		// Parte de um estado limpo: sem toxics e com todos os proxies ligados.
		err = env.Toxiproxy().Reset(ctx)
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	code := m.Run()

	// Rede de segurança: além do auditor de cada teste, a suíte inteira termina
	// com o sistema íntegro (C1).
	if !finalAudit() {
		code = 1
	}
	return code
}

func finalAudit() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rep, elapsed, err := env.AuditUntilQuiescent(ctx, 3*time.Minute)
	if err != nil {
		fmt.Fprintf(os.Stderr, "\nAUDITORIA FINAL (C1): não foi possível obter o relatório do auditor: %v\n", err)
		return false
	}
	if problems := testkit.AuditProblems(rep, true); len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "\nAUDITORIA FINAL (C1) FALHOU após %s:\n  - %s\n%s",
			elapsed.Round(time.Millisecond), strings.Join(problems, "\n  - "), testkit.FormatAuditReport(rep))
		return false
	}
	fmt.Fprintf(os.Stderr, "\nAUDITORIA FINAL (C1) OK após %s\n", elapsed.Round(time.Millisecond))
	return true
}
