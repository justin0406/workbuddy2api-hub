package main

import (
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

func TestReadTwiceAcceptsMatch(t *testing.T) {
	pw, err := readTwice(strings.NewReader("correct-horse-battery\ncorrect-horse-battery\n"))
	if err != nil {
		t.Fatalf("readTwice: %v", err)
	}
	if pw != "correct-horse-battery" {
		t.Fatalf("pw = %q", pw)
	}
}

func TestReadTwiceRetriesOnMismatchAndShort(t *testing.T) {
	// 第一次太短被拒；第二次两遍不一致被拒；第三次成功。全部在同一输入流里排队。
	in := "short\nabcdefgh\nxyz12345\nultimate-passphrase\nultimate-passphrase\n"
	pw, err := readTwice(strings.NewReader(in))
	if err != nil {
		t.Fatalf("readTwice: %v", err)
	}
	if pw != "ultimate-passphrase" {
		t.Fatalf("pw = %q", pw)
	}
}

func TestReadTwiceEOFIsError(t *testing.T) {
	if _, err := readTwice(strings.NewReader("only-one-line\n")); err == nil {
		t.Fatal("EOF without confirmation should error")
	}
}

func TestValidatePw(t *testing.T) {
	if err := validatePw("short"); err == nil {
		t.Fatal("short password accepted")
	}
	if err := validatePw("correct-horse-battery"); err != nil {
		t.Fatalf("good password rejected: %v", err)
	}
	if auth.PanelPasswordMinLen != 8 {
		t.Fatalf("min len changed without updating tests: %d", auth.PanelPasswordMinLen)
	}
}
