package db

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

const postgresUniqueViolationCode = "23505"

func postgresError(err error) (*pgconn.PgError, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil, false
	}
	return pgErr, true
}

func isUniqueViolation(err error) bool {
	pgErr, ok := postgresError(err)
	return ok && pgErr.Code == postgresUniqueViolationCode
}

func isUniqueViolationOnConstraint(err error, constraintName string) bool {
	pgErr, ok := postgresError(err)
	return ok &&
		pgErr.Code == postgresUniqueViolationCode &&
		pgErr.ConstraintName == constraintName
}

func IsRetryableTransactionRollback(err error) bool {
	for err != nil {
		if pg, ok := err.(*pgconn.PgError); ok {
			return pg.Code == "40001" || pg.Code == "40P01"
		}
		err = errors.Unwrap(err)
	}
	return false
}
