// Comando psp sobe um banco simulado do Urubu do Pix (seção 6.1 dos contratos).
// O mesmo binário roda como psp-a, psp-b e psp-c: o que muda é o PSP_ISPB e o
// banco de dados de cada instância.
package main

import (
	"github.com/Deivison-Costaa/urubu-do-pix/internal/psp"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

func main() {
	platform.Run("psp", psp.Run)
}
