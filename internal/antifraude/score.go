package antifraude

import (
	"hash/fnv"
	"math"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Versões do modelo. A v2 é o mesmo modelo da v1 com uma regra extra para
// valores altos; existe para demonstrar o canary.
const (
	ModelV1 = "v1"
	ModelV2 = "v2"
)

const (
	// urubuAmountCents é o "valor do urubu" (R$ 666,66): sempre score 99.
	urubuAmountCents = 66666
	urubuScore       = 99

	// baseScale é o fator da escala logarítmica do valor.
	baseScale = 18

	// highAmountBase é a base a partir da qual o motivo "high_amount" é registrado.
	highAmountBase = 54

	// interPSPPoints é o acréscimo quando pagador e recebedor são de ISPBs diferentes.
	interPSPPoints = 5

	// noiseRange define o ruído determinístico: valores de 0 a 4.
	noiseRange = 5

	// v2HighValueCents é o limite (R$ 5.000) acima do qual a v2 acrescenta v2HighValuePoints.
	v2HighValueCents  = 500000
	v2HighValuePoints = 10

	scoreMin = 0
	scoreMax = 100
)

// Score calcula o score de risco (0 a 100) e os motivos da requisição na versão
// de modelo dada. É função pura: a mesma entrada sempre produz a mesma saída,
// o que permite repetir a consulta por hedging sem mudar a decisão.
func Score(req contracts.ScoreRequest, version string) (int, []string) {
	if req.AmountCents == urubuAmountCents {
		return urubuScore, []string{"urubu_amount"}
	}

	base := baseScore(req.AmountCents)
	score := base
	var reasons []string
	if base >= highAmountBase {
		reasons = append(reasons, "high_amount")
	}
	if req.PayerISPB != req.PayeeISPB {
		score += interPSPPoints
		reasons = append(reasons, "inter_psp")
	}
	score += noise(req.EndToEndID)
	if version == ModelV2 && req.AmountCents > v2HighValueCents {
		score += v2HighValuePoints
		reasons = append(reasons, "v2_high_value_rule")
	}
	return clamp(score), reasons
}

// baseScore é a parte do score que cresce com o valor, em escala logarítmica:
// round(18 * log10(1 + reais)).
func baseScore(amountCents int64) int {
	// Valores negativos são barrados na validação; aqui só evitamos o log de um
	// número não positivo, que daria -Inf ou NaN.
	if amountCents < 0 {
		amountCents = 0
	}
	reais := float64(amountCents) / 100
	return int(math.Round(baseScale * math.Log10(1+reais)))
}

// noise devolve um valor de 0 a 4 derivado do end_to_end_id, com FNV. A mesma
// requisição sempre recebe o mesmo ruído.
func noise(endToEndID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(endToEndID)) // hash.Hash nunca devolve erro
	return int(h.Sum32() % noiseRange)
}

func clamp(score int) int {
	return min(max(score, scoreMin), scoreMax)
}
