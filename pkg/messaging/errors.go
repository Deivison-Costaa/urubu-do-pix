package messaging

import (
	"errors"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// permanentError marca um erro que nunca vai passar por retry.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marca err como irrecuperável: o consumidor não faz retry e envia a
// mensagem direto para a DLQ. Use para payload inválido, tipo desconhecido e
// qualquer outra falha que repetir não resolve. Permanent(nil) é nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	if IsPermanent(err) {
		return err
	}
	return &permanentError{err: err}
}

// IsPermanent informa se err (ou algum erro da sua cadeia) foi marcado com
// Permanent. Um envelope inválido (contracts.ErrInvalidEnvelope) também conta
// como permanente, mesmo que o handler esqueça de marcá-lo.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	var p *permanentError
	return errors.As(err, &p) || errors.Is(err, contracts.ErrInvalidEnvelope)
}
