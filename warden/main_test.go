package main

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadPluginLineSkipsOversizedAndContinues(t *testing.T) {
	input := strings.Repeat("a", 100) + "\n" + `{"type":"new"}` + "\n"
	r := bufio.NewReaderSize(strings.NewReader(input), 8)

	if _, err := readPluginLine(r, 50); !errors.Is(err, errLineTooLong) {
		t.Fatalf("first line err=%v want errLineTooLong", err)
	}
	line, err := readPluginLine(r, 50)
	if err != nil {
		t.Fatalf("second line err=%v", err)
	}
	if got := string(line); got != `{"type":"new"}` {
		t.Fatalf("second line=%q", got)
	}
	if _, err := readPluginLine(r, 50); !errors.Is(err, io.EOF) {
		t.Fatalf("final err=%v want EOF", err)
	}
}

func TestReadPluginLineTrailingLineWithoutNewline(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader(`{"type":"new"}`), 8)
	line, err := readPluginLine(r, 50)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if got := string(line); got != `{"type":"new"}` {
		t.Fatalf("line=%q", got)
	}
	if _, err := readPluginLine(r, 50); !errors.Is(err, io.EOF) {
		t.Fatalf("final err=%v want EOF", err)
	}
}
