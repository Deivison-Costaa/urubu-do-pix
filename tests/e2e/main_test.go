//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// env e gw são compartilhados por todos os testes do pacote (somente leitura
// depois do TestMain; os caches internos do kit são protegidos por mutex).
var (
	env *testkit.Env
	gw  *testkit.Client
)

// finalAuditWait é quanto o TestMain espera o sistema ficar quiescente antes
// de cobrar o relatório final.
const finalAuditWait = 3 * time.Minute

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	env = testkit.NewEnv()
	gw = env.Gateway()

	// Falha rápido e com mensagem clara se o ambiente não estiver no ar.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := env.Preflight(ctx, testkit.PreflightOptions{Kafka: true})
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	code := m.Run()

	// C1: depois de toda a suíte, o auditor precisa fechar as contas.
	if !finalAudit() {
		code = 1
	}
	return code
}

// finalAudit exige um relatório do auditor quiescente e sem invariantes
// violadas; imprime o relatório no stderr quando falha.
func finalAudit() bool {
	ctx, cancel := context.WithTimeout(context.Background(), finalAuditWait+time.Minute)
	defer cancel()
	rep, elapsed, err := env.AuditUntilQuiescent(ctx, finalAuditWait)
	if err != nil {
		fmt.Fprintf(os.Stderr, "\nAUDITORIA FINAL (C1): não foi possível obter o relatório do auditor: %v\n", err)
		return false
	}
	if problems := testkit.AuditProblems(rep, true); len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "\nAUDITORIA FINAL (C1) FALHOU após %s:\n  - %s\n%s",
			elapsed.Round(time.Millisecond), strings.Join(problems, "\n  - "), testkit.FormatAuditReport(rep))
		return false
	}
	fmt.Fprintf(os.Stderr, "\nAUDITORIA FINAL (C1) OK após %s\n%s", elapsed.Round(time.Millisecond), testkit.FormatAuditReport(rep))
	return true
}
