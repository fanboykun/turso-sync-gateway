package database

import (
	"bytes"
	"fmt"
	"io"
	"os"
)

// Responses larger than this go to a temporary file.
const maxInMemory = 4 << 20

// Response is a complete answer of tursodb, in memory or in a temporary file.
type Response struct {
	Status      int
	ContentType string
	Size        int64
	Body        io.Reader
	file        *os.File
}

func (r *Response) fill(src io.Reader) error {
	var head bytes.Buffer
	n, err := io.CopyN(&head, src, maxInMemory)
	r.Size, r.Body = n, &head
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if r.file, err = os.CreateTemp("", "turso-sync-gateway-*"); err != nil {
		return fmt.Errorf("buffer response: %w", err)
	}
	n, err = io.Copy(r.file, src)
	if err != nil {
		return err
	}
	if _, err := r.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	r.Size += n
	r.Body = io.MultiReader(&head, r.file)
	return nil
}

func (r *Response) Close() {
	if r.file != nil {
		r.file.Close()
		os.Remove(r.file.Name())
	}
}
