package cachefs

import (
	"errors"
	"os"
)

// tempFile is a temporary file that is deleted as soon as it is created, so it
// is cleaned up when it is closed or the process exits.
type tempFile struct {
	*os.File
}

func newTempFile(dir, name string) (*tempFile, error) {
	f, err := os.CreateTemp(dir, name+"-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, errors.Join(errors.New("delete temporary file"), err)
	}
	return &tempFile{File: f}, nil
}
