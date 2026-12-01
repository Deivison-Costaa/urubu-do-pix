// Package contracts define os contratos compartilhados entre os serviços do
// Urubu do Pix: participantes, identificadores, tópicos, mensagens assíncronas
// e DTOs das APIs HTTP. É o único ponto de acoplamento entre serviços: nenhum
// serviço importa o pacote interno (internal/...) de outro.
package contracts

// Participant é uma instituição participante do arranjo (um PSP).
type Participant struct {
	ISPB    string // 8 dígitos, identifica a instituição no SPI e no DICT
	Slug    string // a, b, c: usado nas rotas do gateway (/psp-a/...)
	Name    string
	Service string // nome do serviço no Compose e CN do certificado mTLS (psp-a)
}

// Participants é o cadastro fixo de PSPs do ambiente simulado.
var Participants = []Participant{
	{ISPB: "00000001", Slug: "a", Name: "Banco Carcará", Service: "psp-a"},
	{ISPB: "00000002", Slug: "b", Name: "Banco Gavião", Service: "psp-b"},
	{ISPB: "00000003", Slug: "c", Name: "Banco Coruja", Service: "psp-c"},
}

// ParticipantByISPB procura um participante pelo ISPB.
func ParticipantByISPB(ispb string) (Participant, bool) {
	for _, p := range Participants {
		if p.ISPB == ispb {
			return p, true
		}
	}
	return Participant{}, false
}

// ParticipantByService procura um participante pelo nome do serviço, que é
// também o CN do certificado mTLS (psp-a, psp-b...).
func ParticipantByService(service string) (Participant, bool) {
	for _, p := range Participants {
		if p.Service == service {
			return p, true
		}
	}
	return Participant{}, false
}

// ParticipantBySlug procura um participante pelo slug usado nas rotas.
func ParticipantBySlug(slug string) (Participant, bool) {
	for _, p := range Participants {
		if p.Slug == slug {
			return p, true
		}
	}
	return Participant{}, false
}
