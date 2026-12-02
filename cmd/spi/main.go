// Comando spi é o liquidante central do Urubu do Pix: orquestra a SAGA do
// pagamento e move o dinheiro entre as contas de reserva dos bancos. Toda a
// lógica está em internal/spi; este arquivo só entrega o serviço ao runner.
package main

import (
	"github.com/Deivison-Costaa/urubu-do-pix/internal/spi"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

func main() {
	platform.Run("spi", spi.Run)
}
