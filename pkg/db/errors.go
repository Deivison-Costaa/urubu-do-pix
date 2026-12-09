package db

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Códigos SQLSTATE usados por este pacote.
const (
	sqlStateUniqueViolation    = "23505"
	sqlStateSerializationError = "40001"
	sqlStateDeadlockDetected   = "40P01"
)

// hasSQLState diz se algum erro da cadeia é um erro do PostgreSQL com um dos
// códigos informados.
func hasSQLState(err error, codes ...string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	for _, c := range codes {
		if pgErr.Code == c {
			return true
		}
	}
	return false
}

// IsUniqueViolation informa se err (ou algum erro embrulhado nele) é uma
// violação de unicidade do PostgreSQL (23505).
func IsUniqueViolation(err error) bool {
	return hasSQLState(err, sqlStateUniqueViolation)
}

// isRetryable informa se a transação inteira pode ser refeita: falha de
// serialização (40001) ou deadlock detectado (40P01).
func isRetryable(err error) bool {
	return hasSQLState(err, sqlStateSerializationError, sqlStateDeadlockDetected)
}

// Ping devolve uma função de verificação de saúde do banco, no formato usado
// pelos checks de readiness (/readyz).
func Ping(pool *pgxpool.Pool) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return pool.Ping(ctx)
	}
}
