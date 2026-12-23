package gitlease

import "errors"

var (
	errSignerUnavailable = errors.New("git lease signer is not configured")
	errGrantIncomplete   = errors.New("git lease grant is incomplete")
	errRepositoryKey     = errors.New("git lease repository key does not match its URL")
	ErrInvalid           = errors.New("git lease is invalid")
)
