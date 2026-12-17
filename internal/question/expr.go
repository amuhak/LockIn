package question

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var validThousandsNumberRe = regexp.MustCompile(`^[+-]?\d{1,3}(,\d{3})+(\.\d+)?([eE][+-]?\d+)?$`)

const maxExprDepth = 64

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokNumber
	tokIdent
	tokPlus
	tokMinus
	tokMul
	tokDiv
	tokPow
	tokLParen
	tokRParen
	tokComma
)

type exprToken struct {
	kind tokenKind
	text string
	num  float64
}

// EvalExpr safely evaluates a mathematical expression using a recursive-descent parser.
// Supports +, -, *, /, ^ (right-associative), unary +/-, parentheses, scientific floats,
// constants (pi, e), and functions (abs, sqrt, floor, ceil, round, min, max, ln, log,
// log2, log10, exp, pow). Maximum nesting depth is 64.
func EvalExpr(expr string) (float64, error) {
	tokens, err := tokenizeExpr(expr)
	if err != nil {
		return 0, err
	}
	p := &exprParser{tokens: tokens}
	val, err := p.parseExpr(0)
	if err != nil {
		return 0, err
	}
	if p.peek().kind != tokEOF {
		return 0, fmt.Errorf("unexpected trailing token %q", p.peek().text)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, errors.New("expression result is not finite")
	}
	return val, nil
}

func tokenizeExpr(s string) ([]exprToken, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty expression")
	}
	var tokens []exprToken
	i := 0
	for i < len(s) {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			i++
			continue
		}
		switch ch {
		case '+':
			tokens = append(tokens, exprToken{kind: tokPlus, text: "+"})
			i++
		case '-':
			tokens = append(tokens, exprToken{kind: tokMinus, text: "-"})
			i++
		case '*':
			tokens = append(tokens, exprToken{kind: tokMul, text: "*"})
			i++
		case '/':
			tokens = append(tokens, exprToken{kind: tokDiv, text: "/"})
			i++
		case '^':
			tokens = append(tokens, exprToken{kind: tokPow, text: "^"})
			i++
		case '(':
			tokens = append(tokens, exprToken{kind: tokLParen, text: "("})
			i++
		case ')':
			tokens = append(tokens, exprToken{kind: tokRParen, text: ")"})
			i++
		case ',':
			tokens = append(tokens, exprToken{kind: tokComma, text: ","})
			i++
		default:
			if isDigit(ch) || ch == '.' {
				tok, nextIdx, err := scanNumber(s, i)
				if err != nil {
					return nil, err
				}
				tokens = append(tokens, tok)
				i = nextIdx
			} else if isIdentStart(ch) {
				start := i
				i++
				for i < len(s) && (isIdentStart(s[i]) || isDigit(s[i])) {
					i++
				}
				tokens = append(tokens, exprToken{kind: tokIdent, text: s[start:i]})
			} else {
				return nil, fmt.Errorf("unexpected character %q at position %d", ch, i)
			}
		}
	}
	tokens = append(tokens, exprToken{kind: tokEOF})
	return tokens, nil
}

func scanNumber(s string, start int) (exprToken, int, error) {
	i := start
	hasDigits := false
	for i < len(s) && isDigit(s[i]) {
		hasDigits = true
		i++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && isDigit(s[i]) {
			hasDigits = true
			i++
		}
	}
	if !hasDigits {
		return exprToken{}, 0, fmt.Errorf("invalid number near position %d", start)
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && isDigit(s[i]) {
			expDigits++
			i++
		}
		if expDigits == 0 {
			return exprToken{}, 0, fmt.Errorf("malformed exponent in %q", s[start:i])
		}
	}
	if i < len(s) && (s[i] == '.' || isIdentStart(s[i])) {
		return exprToken{}, 0, fmt.Errorf("invalid number syntax near %q", s[start:i+1])
	}
	raw := s[start:i]
	val, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return exprToken{}, 0, fmt.Errorf("invalid or overflowing number %q", raw)
	}
	return exprToken{kind: tokNumber, text: raw, num: val}, i, nil
}

func isDigit(ch byte) bool {
	return ch >= '0' && ch <= '9'
}

func isIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

type exprParser struct {
	tokens []exprToken
	pos    int
}

func (p *exprParser) peek() exprToken {
	if p.pos >= len(p.tokens) {
		return exprToken{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *exprParser) next() exprToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *exprParser) parseExpr(depth int) (float64, error) {
	if depth > maxExprDepth {
		return 0, fmt.Errorf("expression nesting depth exceeds %d", maxExprDepth)
	}
	val, err := p.parseTerm(depth)
	if err != nil {
		return 0, err
	}
	for {
		tok := p.peek()
		if tok.kind != tokPlus && tok.kind != tokMinus {
			break
		}
		p.next()
		rhs, err := p.parseTerm(depth)
		if err != nil {
			return 0, err
		}
		if tok.kind == tokPlus {
			val += rhs
		} else {
			val -= rhs
		}
		if err := checkFinite(val); err != nil {
			return 0, err
		}
	}
	return val, nil
}

func (p *exprParser) parseTerm(depth int) (float64, error) {
	val, err := p.parseUnary(depth)
	if err != nil {
		return 0, err
	}
	for {
		tok := p.peek()
		if tok.kind != tokMul && tok.kind != tokDiv {
			break
		}
		p.next()
		rhs, err := p.parseUnary(depth)
		if err != nil {
			return 0, err
		}
		if tok.kind == tokMul {
			val *= rhs
		} else {
			if rhs == 0 {
				return 0, errors.New("division by zero")
			}
			val /= rhs
		}
		if err := checkFinite(val); err != nil {
			return 0, err
		}
	}
	return val, nil
}

func (p *exprParser) parseUnary(depth int) (float64, error) {
	if depth > maxExprDepth {
		return 0, fmt.Errorf("expression nesting depth exceeds %d", maxExprDepth)
	}
	tok := p.peek()
	if tok.kind == tokPlus || tok.kind == tokMinus {
		p.next()
		val, err := p.parseUnary(depth + 1)
		if err != nil {
			return 0, err
		}
		if tok.kind == tokMinus {
			val = -val
		}
		return val, checkFinite(val)
	}
	return p.parsePower(depth)
}

func (p *exprParser) parsePower(depth int) (float64, error) {
	if depth > maxExprDepth {
		return 0, fmt.Errorf("expression nesting depth exceeds %d", maxExprDepth)
	}
	base, err := p.parsePrimary(depth)
	if err != nil {
		return 0, err
	}
	if p.peek().kind == tokPow {
		p.next()
		exp, err := p.parseUnary(depth + 1)
		if err != nil {
			return 0, err
		}
		val := math.Pow(base, exp)
		if err := checkFinite(val); err != nil {
			return 0, err
		}
		return val, nil
	}
	return base, nil
}

func (p *exprParser) parsePrimary(depth int) (float64, error) {
	tok := p.next()
	switch tok.kind {
	case tokNumber:
		return tok.num, nil
	case tokLParen:
		val, err := p.parseExpr(depth + 1)
		if err != nil {
			return 0, err
		}
		if p.peek().kind != tokRParen {
			return 0, errors.New("missing closing parenthesis ')'")
		}
		p.next()
		return val, nil
	case tokIdent:
		name := strings.ToLower(tok.text)
		if p.peek().kind == tokLParen {
			p.next() // consume '('
			if depth+1 > maxExprDepth {
				return 0, fmt.Errorf("expression nesting depth exceeds %d", maxExprDepth)
			}
			var args []float64
			if p.peek().kind != tokRParen {
				for {
					arg, err := p.parseExpr(depth + 1)
					if err != nil {
						return 0, err
					}
					args = append(args, arg)
					if p.peek().kind == tokComma {
						p.next()
						continue
					}
					break
				}
			}
			if p.peek().kind != tokRParen {
				return 0, fmt.Errorf("missing closing ')' after arguments to %s", tok.text)
			}
			p.next()
			return evalFunc(name, args)
		}
		switch name {
		case "pi":
			return math.Pi, nil
		case "e":
			return math.E, nil
		default:
			return 0, fmt.Errorf("unknown identifier %q", tok.text)
		}
	case tokEOF:
		return 0, errors.New("unexpected end of expression")
	default:
		return 0, fmt.Errorf("unexpected token %q", tok.text)
	}
}

func evalFunc(name string, args []float64) (float64, error) {
	switch name {
	case "abs":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		return math.Abs(args[0]), nil
	case "sqrt":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		if args[0] < 0 {
			return 0, errors.New("sqrt of negative number")
		}
		return math.Sqrt(args[0]), nil
	case "floor":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		return math.Floor(args[0]), nil
	case "ceil":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		return math.Ceil(args[0]), nil
	case "round":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		return math.Round(args[0]), nil
	case "ln", "log":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		if args[0] <= 0 {
			return 0, fmt.Errorf("%s domain error: argument must be > 0", name)
		}
		return math.Log(args[0]), nil
	case "log2":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		if args[0] <= 0 {
			return 0, errors.New("log2 domain error: argument must be > 0")
		}
		return math.Log2(args[0]), nil
	case "log10":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		if args[0] <= 0 {
			return 0, errors.New("log10 domain error: argument must be > 0")
		}
		return math.Log10(args[0]), nil
	case "exp":
		if err := requireArgs(name, args, 1); err != nil {
			return 0, err
		}
		v := math.Exp(args[0])
		return v, checkFinite(v)
	case "pow":
		if err := requireArgs(name, args, 2); err != nil {
			return 0, err
		}
		v := math.Pow(args[0], args[1])
		return v, checkFinite(v)
	case "min":
		if len(args) < 1 {
			return 0, errors.New("min requires at least 1 argument")
		}
		m := args[0]
		for _, a := range args[1:] {
			if a < m {
				m = a
			}
		}
		return m, nil
	case "max":
		if len(args) < 1 {
			return 0, errors.New("max requires at least 1 argument")
		}
		m := args[0]
		for _, a := range args[1:] {
			if a > m {
				m = a
			}
		}
		return m, nil
	default:
		return 0, fmt.Errorf("unknown function %q", name)
	}
}

func requireArgs(name string, args []float64, want int) error {
	if len(args) != want {
		return fmt.Errorf("%s expects %d argument(s), got %d", name, want, len(args))
	}
	return nil
}

func checkFinite(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("arithmetic overflow or undefined result")
	}
	return nil
}

// ParseNumericInput parses user-entered numeric text, stripping surrounding whitespace,
// optional matching unit suffix (case-insensitive), and thousands commas.
// When acceptFractions is true, rational expressions like "3/8" or "-5/16" are evaluated.
func ParseNumericInput(raw string, unit string, acceptFractions bool) (float64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty numeric input")
	}

	if u := strings.TrimSpace(unit); u != "" && len(s) > len(u) {
		if strings.EqualFold(s[len(s)-len(u):], u) {
			before := s[:len(s)-len(u)]
			lastRune := rune(before[len(before)-1])
			firstUnitRune := rune(u[0])
			if !unicode.IsLetter(firstUnitRune) || unicode.IsSpace(lastRune) || unicode.IsDigit(lastRune) {
				trimmed := strings.TrimSpace(before)
				if trimmed != "" {
					s = trimmed
				}
			}
		}
	}

	if strings.ContainsAny(s, "_") {
		return 0, errors.New("invalid character '_' in numeric input")
	}

	if acceptFractions && strings.Contains(s, "/") {
		parts := strings.Split(s, "/")
		if len(parts) != 2 {
			return 0, errors.New("invalid fraction syntax")
		}
		num, err := parseCleanFloat(strings.TrimSpace(parts[0]))
		if err != nil {
			return 0, fmt.Errorf("invalid fraction numerator: %w", err)
		}
		den, err := parseCleanFloat(strings.TrimSpace(parts[1]))
		if err != nil {
			return 0, fmt.Errorf("invalid fraction denominator: %w", err)
		}
		if den == 0 {
			return 0, errors.New("division by zero in fraction")
		}
		val := num / den
		if err := checkFinite(val); err != nil {
			return 0, err
		}
		return val, nil
	}

	return parseCleanFloat(s)
}

func parseCleanFloat(s string) (float64, error) {
	if s == "" {
		return 0, errors.New("empty numeric value")
	}
	if strings.Contains(s, ",") {
		if !validThousandsNumberRe.MatchString(s) {
			return 0, errors.New("malformed comma or decimal comma in numeric input; use '.' for decimals")
		}
		s = strings.ReplaceAll(s, ",", "")
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "0x") || strings.Contains(lower, "nan") || strings.Contains(lower, "inf") {
		return 0, fmt.Errorf("invalid numeric literal %q", s)
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("invalid numeric value %q", s)
	}
	return v, nil
}
