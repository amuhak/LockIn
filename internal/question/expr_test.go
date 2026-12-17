package question

import (
	"math"
	"strings"
	"testing"
)

func TestEvalExpr_Success(t *testing.T) {
	tests := []struct {
		name string
		expr string
		want float64
		tol  float64
	}{
		{
			name: "Kurose Ross TimeoutInterval",
			expr: "84 + 4*(0.75*12 + 0.25*abs(112 - 84))",
			want: 148,
			tol:  1e-9,
		},
		{
			name: "RFC 6298 TimeoutInterval",
			expr: "84 + 4*(0.75*12 + 0.25*abs(80 - 112))",
			want: 152,
			tol:  1e-9,
		},
		{
			name: "Operator precedence",
			expr: "2 + 3 * 4^2 - 10 / 2",
			want: 45,
			tol:  1e-9,
		},
		{
			name: "Right associative exponentiation",
			expr: "2^3^2",
			want: 512,
			tol:  1e-9,
		},
		{
			name: "Unary minus and power",
			expr: "-2^2 + (-2)^2 + 2^-2",
			want: 0.25,
			tol:  1e-9,
		},
		{
			name: "Scientific notation",
			expr: "1e-3 + 2.5E-3",
			want: 0.0035,
			tol:  1e-12,
		},
		{
			name: "Functions min max sqrt log2",
			expr: "min(10, 4, 7) + max(1, 9, 3) + sqrt(81) + log2(1024)",
			want: 4 + 9 + 9 + 10,
			tol:  1e-9,
		},
		{
			name: "Rounding and logs and pow",
			expr: "floor(3.9) + ceil(3.1) + round(3.5) + log10(1000) + ln(e) + log(e) + exp(0) + pow(2, 5)",
			want: 3 + 4 + 4 + 3 + 1 + 1 + 1 + 32,
			tol:  1e-9,
		},
		{
			name: "Constant pi",
			expr: "2 * pi",
			want: 2 * math.Pi,
			tol:  1e-12,
		},
		{
			name: "Max nesting depth 64 allowed",
			expr: strings.Repeat("(", 64) + "42" + strings.Repeat(")", 64),
			want: 42,
			tol:  1e-9,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvalExpr(tc.expr)
			if err != nil {
				t.Fatalf("EvalExpr(%q) unexpected error: %v", tc.expr, err)
			}
			if math.Abs(got-tc.want) > tc.tol {
				t.Fatalf("EvalExpr(%q) = %v, want %v", tc.expr, got, tc.want)
			}
		})
	}
}

func TestEvalExpr_Errors(t *testing.T) {
	tests := []struct {
		name string
		expr string
	}{
		{name: "Empty", expr: "   "},
		{name: "Division by zero literal", expr: "10 / 0"},
		{name: "Division by zero computed", expr: "5 / (3 - 3)"},
		{name: "Overflow multiply", expr: "1e308 * 10"},
		{name: "Overflow exp", expr: "exp(1000)"},
		{name: "NaN sqrt negative", expr: "sqrt(-1)"},
		{name: "NaN pow fractional negative", expr: "pow(-2, 0.5)"},
		{name: "Inf pow zero negative", expr: "pow(0, -1)"},
		{name: "Log zero", expr: "ln(0)"},
		{name: "Deep nesting > 64 parens", expr: strings.Repeat("(", 65) + "1" + strings.Repeat(")", 65)},
		{name: "Deep nesting > 64 funcs", expr: strings.Repeat("abs(", 65) + "1" + strings.Repeat(")", 65)},
		{name: "Invalid identifier", expr: "foo + 1"},
		{name: "Unknown function", expr: "sin(1)"},
		{name: "Trailing garbage", expr: "2 + 3 extra"},
		{name: "Implicit multiplication rejected", expr: "2(3)"},
		{name: "Unclosed paren", expr: "(2 + 3"},
		{name: "Wrong arity", expr: "pow(2)"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			val, err := EvalExpr(tc.expr)
			if err == nil {
				t.Fatalf("EvalExpr(%q) expected error, got %v", tc.expr, val)
			}
		})
	}
}

func TestParseNumericInput(t *testing.T) {
	tests := []struct {
		name            string
		raw             string
		unit            string
		acceptFractions bool
		want            float64
		wantErr         bool
	}{
		{name: "Integer", raw: " 148 ", want: 148},
		{name: "Negative decimal", raw: "-3.125", want: -3.125},
		{name: "Thousands comma", raw: "1,024", want: 1024},
		{name: "Negative thousands comma", raw: "-1,024", want: -1024},
		{name: "Signed thousands comma with exponent", raw: "+1,234,567.5e-2", want: 12345.675},
		{name: "Thousands comma integer with exponent", raw: "1,234E3", want: 1234000},
		{name: "Large comma decimal", raw: "1,234,567.5", want: 1234567.5},
		{name: "Thousands comma in fraction", raw: "1,000/2", acceptFractions: true, want: 500},
		{name: "Decimal comma rejected 1,5", raw: "1,5", wantErr: true},
		{name: "Decimal comma rejected 3,14", raw: "3,14", wantErr: true},
		{name: "Decimal comma rejected 12,34", raw: "12,34", wantErr: true},
		{name: "Malformed thousands grouping 1000,000", raw: "1000,000", wantErr: true},
		{name: "Malformed thousands grouping 1,23", raw: "1,23", wantErr: true},
		{name: "European grouping 1.234,56 rejected", raw: "1.234,56", wantErr: true},
		{name: "Comma in fraction part rejected", raw: "1,234.56,78", wantErr: true},
		{name: "Comma in exponent rejected", raw: "1e1,000", wantErr: true},
		{name: "Leading comma rejected", raw: ",100", wantErr: true},
		{name: "Trailing comma rejected", raw: "1,000,", wantErr: true},
		{name: "Decimal comma with unit rejected", raw: "3,14 ms", unit: "ms", wantErr: true},
		{name: "Malformed comma in fraction rejected", raw: "1,5/2", acceptFractions: true, wantErr: true},
		{name: "Scientific", raw: "1.5e-3", want: 0.0015},
		{name: "Fraction positive", raw: "3/8", acceptFractions: true, want: 0.375},
		{name: "Fraction negative", raw: "-5/16", acceptFractions: true, want: -0.3125},
		{name: "Fraction with unit", raw: "3/8 ms", unit: "ms", acceptFractions: true, want: 0.375},
		{name: "Fraction disallowed", raw: "3/8", acceptFractions: false, wantErr: true},
		{name: "Fraction div zero", raw: "3/0", acceptFractions: true, wantErr: true},
		{name: "Unit with space", raw: "148 ms", unit: "ms", want: 148},
		{name: "Unit uppercase no space", raw: "148MS", unit: "ms", want: 148},
		{name: "Wrong unit", raw: "148 kbps", unit: "ms", wantErr: true},
		{name: "Empty", raw: "   ", wantErr: true},
		{name: "Garbage", raw: "abc", wantErr: true},
		{name: "NaN", raw: "NaN", wantErr: true},
		{name: "Inf", raw: "Inf", wantErr: true},
		{name: "Underscore rejected", raw: "1_000", wantErr: true},
		{name: "Double comma rejected", raw: "1,,000", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseNumericInput(tc.raw, tc.unit, tc.acceptFractions)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseNumericInput(%q) expected error, got %v", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseNumericInput(%q) unexpected error: %v", tc.raw, err)
			}
			if math.Abs(got-tc.want) > 1e-12 {
				t.Fatalf("ParseNumericInput(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
