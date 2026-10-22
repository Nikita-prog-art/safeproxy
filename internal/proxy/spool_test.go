package proxy

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func TestSpoolMemory(t *testing.T) {
	spool, err := ReadSpool(strings.NewReader("hello"), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	if spool.file != nil || spool.Size() != 5 {
		t.Fatalf("spool = %+v", spool)
	}
	for i := 0; i < 2; i++ {
		reader, err := spool.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || string(data) != "hello" {
			t.Fatalf("read %d = %q, %v", i, data, err)
		}
	}
}

func TestSpoolSpillsToFileAndReplays(t *testing.T) {
	content := strings.Repeat("x", memorySpoolLimit+1024)
	spool, err := ReadSpool(strings.NewReader(content), 0)
	if err != nil {
		t.Fatal(err)
	}
	if spool.file == nil {
		t.Fatal("expected a temporary file")
	}
	name := spool.file.Name()
	for i := 0; i < 2; i++ {
		reader, err := spool.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || string(data) != content {
			t.Fatalf("read %d: len=%d err=%v", i, len(data), err)
		}
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file still exists: %v", err)
	}
}

func TestSpoolTooLarge(t *testing.T) {
	_, err := ReadSpool(strings.NewReader("0123456789"), 5)
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestSpoolBytesAndNil(t *testing.T) {
	spool := NewSpoolBytes([]byte("abc"))
	if spool.Size() != 3 {
		t.Fatalf("size = %d", spool.Size())
	}
	data, err := spool.Bytes()
	if err != nil || string(data) != "abc" {
		t.Fatalf("bytes = %q, %v", data, err)
	}
	empty, err := ReadSpool(nil, 10)
	if err != nil || empty.Size() != 0 {
		t.Fatalf("nil = %+v, %v", empty, err)
	}
}
