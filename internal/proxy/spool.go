package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrBodyTooLarge is returned when a request exceeds server.max_request_bytes.
var ErrBodyTooLarge = errors.New("request body too large")

const memorySpoolLimit = 4 << 20

// Spool holds a request body so it can be replayed for a 401 retry without
// buffering large vision/tool payloads in RAM. Small bodies stay in memory;
// larger ones go to a private temporary file.
type Spool struct {
	mem  []byte
	file *os.File
	size int64
}

// ReadSpool reads r into a Spool, failing once max bytes have been exceeded.
func ReadSpool(r io.Reader, max int64) (*Spool, error) {
	if r == nil {
		return &Spool{}, nil
	}
	spool := &Spool{}
	buffer := make([]byte, 32<<10)
	for {
		n, err := r.Read(buffer)
		if n > 0 {
			if max > 0 && spool.size+int64(n) > max {
				spool.Close()
				return nil, ErrBodyTooLarge
			}
			if err := spool.append(buffer[:n]); err != nil {
				spool.Close()
				return nil, err
			}
		}
		if err == io.EOF {
			return spool, nil
		}
		if err != nil {
			spool.Close()
			return nil, fmt.Errorf("read request body: %w", err)
		}
	}
}

// NewSpoolBytes creates an in-memory Spool.
func NewSpoolBytes(data []byte) *Spool {
	return &Spool{mem: append([]byte(nil), data...), size: int64(len(data))}
}

func (s *Spool) append(chunk []byte) error {
	s.size += int64(len(chunk))
	if s.file == nil && len(s.mem)+len(chunk) <= memorySpoolLimit {
		s.mem = append(s.mem, chunk...)
		return nil
	}
	if s.file == nil {
		file, err := os.CreateTemp("", "safeproxy-body-*")
		if err != nil {
			return fmt.Errorf("create body spool: %w", err)
		}
		if err := file.Chmod(0o600); err != nil {
			file.Close()
			os.Remove(file.Name())
			return fmt.Errorf("chmod body spool: %w", err)
		}
		if _, err := file.Write(s.mem); err != nil {
			file.Close()
			os.Remove(file.Name())
			return fmt.Errorf("write body spool: %w", err)
		}
		s.mem = nil
		s.file = file
	}
	if _, err := s.file.Write(chunk); err != nil {
		return fmt.Errorf("write body spool: %w", err)
	}
	return nil
}

// Open returns a fresh reader over the complete body.
func (s *Spool) Open() (io.ReadCloser, error) {
	if s.file == nil {
		return io.NopCloser(bytes.NewReader(s.mem)), nil
	}
	return os.Open(s.file.Name())
}

// Size is the body length in bytes.
func (s *Spool) Size() int64 { return s.size }

// Bytes returns the complete body. Callers should use it only for small,
// proxy-generated content (for example an upstream error body).
func (s *Spool) Bytes() ([]byte, error) {
	reader, err := s.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

// Close releases the temporary file, if any.
func (s *Spool) Close() error {
	if s.file == nil {
		return nil
	}
	name := s.file.Name()
	err := s.file.Close()
	removeErr := os.Remove(name)
	s.file = nil
	s.mem = nil
	if err != nil {
		return err
	}
	return removeErr
}
