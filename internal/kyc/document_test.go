package kyc

import (
	"errors"
	"testing"
)

func TestValidateDocument(t *testing.T) {
	tests := []struct {
		document string
		want     DocumentType
		wantErr  bool
	}{
		{"529.982.247-25", CPF, false},
		{"52998224725", CPF, false},
		{"111.444.777-35", CPF, false},
		{"529.982.247-24", "", true}, // wrong second check digit
		{"529.982.247-15", "", true}, // wrong first check digit
		{"111.111.111-11", "", true}, // valid digits but all the same
		{"11.222.333/0001-81", CNPJ, false},
		{"11222333000181", CNPJ, false},
		{"11.222.333/0001-80", "", true},
		{"00.000.000/0000-00", "", true},
		{"1234", "", true},
		{"", "", true},
		{"abc", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.document, func(t *testing.T) {
			got, err := ValidateDocument(tt.document)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidDocument) {
					t.Fatalf("ValidateDocument(%q) error = %v, want ErrInvalidDocument", tt.document, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("ValidateDocument(%q) = %q, %v; want %q", tt.document, got, err, tt.want)
			}
		})
	}
}

func TestMask(t *testing.T) {
	if got := Mask("529.982.247-25"); got != "*********25" {
		t.Fatalf("Mask = %q", got)
	}
	if got := Mask("7"); got != "**" {
		t.Fatalf("Mask short = %q", got)
	}
}
