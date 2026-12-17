package cachefs

import (
	"errors"
	"os"
)

// removeFile is os.Remove. Deleting a file just created only fails if
// something else deletes it first, so tests replace it to check the handling.
var removeFile = os.Remove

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
	if err := removeFile(f.Name()); err != nil {
		f.Close()
		return nil, errors.Join(errors.New("delete temporary file"), err)
	}
	return &tempFile{File: f}, nil
}
