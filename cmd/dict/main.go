// Comando dict: diretório de chaves Pix (DICT). Toda a lógica fica em
// internal/dict; aqui só se entrega o serviço ao runner da plataforma.
package main

import (
	"github.com/Deivison-Costaa/urubu-do-pix/internal/dict"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

func main() {
	platform.Run("dict", dict.Run)
}
