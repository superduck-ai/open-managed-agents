//go:build !unix

package jsonl

type dirLock struct{}

func acquireDirLock(_ string) (*dirLock, error) {
	return &dirLock{}, nil
}

func (l *dirLock) release() error {
	return nil
}
