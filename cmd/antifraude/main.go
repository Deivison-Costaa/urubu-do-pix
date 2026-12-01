// Comando antifraude sobe o serviço que dá o score de risco de cada pagamento
// (seção 6.4 dos contratos).
package main

import (
	"context"
	"fmt"

	"github.com/Deivison-Costaa/urubu-do-pix/internal/antifraude"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

func main() {
	platform.Run("antifraude", func(ctx context.Context, app *platform.App) error {
		cfg, err := antifraude.LoadConfig()
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		app.Logger.Info("antifraude configured",
			"model_version", cfg.ModelVersion,
			"reject_score", cfg.RejectScore,
			"latency", cfg.Latency.String(),
			"error_rate", cfg.ErrorRate)

		return app.ServeAPI(ctx, antifraude.NewHandler(cfg, app.Registry, app.RequirePeers))
	})
}
