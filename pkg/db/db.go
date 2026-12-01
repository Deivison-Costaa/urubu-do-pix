// Package db reúne o que todo serviço precisa para falar com o seu PostgreSQL:
// pool de conexões pgx com retry na subida (Connect), migrações SQL embutidas
// no binário (Migrate), transações com retry para conflitos de concorrência
// (WithTx) e pequenos auxiliares para tratar erros do banco.
//
// Cada serviço tem o seu próprio banco; este pacote não conhece o esquema de
// nenhum deles.
package db

import (
	"context"
	"time"
)

// sleepCtx espera d ou até ctx terminar. Devolve false se o contexto terminou
// antes do fim da espera.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
