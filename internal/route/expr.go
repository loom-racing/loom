// Package route implements derived signals: each route publishes one
// signal computed from an expression over other signals, e.g.
//
//	to = "cluster.speed_kmh"
//	expr = "car.speed * 3.6"
//
// Routes live in profiles (a base profile plus one per game) that switch
// automatically when a game session starts.
package route

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

// signalRef matches dotted signal names such as input.throttle.raw. Plain
// identifiers (abs, max, true) are left to the expression language.
var signalRef = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)+`)

// Compiled is a ready-to-run route expression.
type Compiled struct {
	Source string
	Deps   []string // signals the expression reads, in placeholder order
	prog   *vm.Program
}

// rewrite replaces signal names outside string literals with placeholder
// variables s0, s1, ... and returns the signal list.
func rewrite(src string) (string, []string, error) {
	var out strings.Builder
	var deps []string
	index := map[string]int{}
	i := 0
	for i < len(src) {
		c := src[i]
		if c == '"' || c == '\'' || c == '`' {
			end := strings.IndexByte(src[i+1:], c)
			if end < 0 {
				return "", nil, errors.New("unterminated string")
			}
			out.WriteString(src[i : i+end+2])
			i += end + 2
			continue
		}
		prevIdent := i > 0 && (isIdent(src[i-1]) || src[i-1] == '.')
		if !prevIdent {
			if loc := signalRef.FindStringIndex(src[i:]); loc != nil && loc[0] == 0 {
				name := src[i : i+loc[1]]
				n, ok := index[name]
				if !ok {
					n = len(deps)
					index[name] = n
					deps = append(deps, name)
				}
				fmt.Fprintf(&out, "s%d", n)
				i += loc[1]
				continue
			}
		}
		out.WriteByte(c)
		i++
	}
	return out.String(), deps, nil
}

func isIdent(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// Helper functions available in expressions, besides expr's builtins
// (abs, min, max, round, floor, ceil, ...) and the ternary a ? b : c.
var helpers = []expr.Option{
	expr.Function("clamp", func(p ...any) (any, error) {
		v, lo, hi := toF(p[0]), toF(p[1]), toF(p[2])
		return math.Min(hi, math.Max(lo, v)), nil
	}, new(func(float64, float64, float64) float64)),
	// map_range(v, in_lo, in_hi, out_lo, out_hi), clamped to the output range.
	expr.Function("map_range", func(p ...any) (any, error) {
		v, a, b, c, d := toF(p[0]), toF(p[1]), toF(p[2]), toF(p[3]), toF(p[4])
		if a == b {
			return c, nil
		}
		t := math.Min(1, math.Max(0, (v-a)/(b-a)))
		return c + t*(d-c), nil
	}, new(func(float64, float64, float64, float64, float64) float64)),
}

func toF(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// Compile parses and type-checks an expression. Every signal is a float.
func Compile(src string) (*Compiled, error) {
	if strings.TrimSpace(src) == "" {
		return nil, errors.New("expression is empty")
	}
	code, deps, err := rewrite(src)
	if err != nil {
		return nil, err
	}
	env := map[string]any{}
	for i := range deps {
		env[fmt.Sprintf("s%d", i)] = 0.0
	}
	opts := append([]expr.Option{expr.Env(env)}, helpers...)
	prog, err := expr.Compile(code, opts...)
	if err != nil {
		return nil, fmt.Errorf("%s", restoreNames(err.Error(), deps))
	}
	return &Compiled{Source: src, Deps: deps, prog: prog}, nil
}

// restoreNames turns placeholders in error messages back into signal names.
func restoreNames(msg string, deps []string) string {
	for i := len(deps) - 1; i >= 0; i-- {
		msg = strings.ReplaceAll(msg, fmt.Sprintf("s%d", i), deps[i])
	}
	return msg
}

// Eval runs the expression with the given dependency values (same order as
// Deps). Booleans become 0/1; other non-numeric results are errors.
func (c *Compiled) Eval(values []float64) (float64, error) {
	env := make(map[string]any, len(values))
	for i, v := range values {
		env[fmt.Sprintf("s%d", i)] = v
	}
	out, err := expr.Run(c.prog, env)
	if err != nil {
		return 0, errors.New(restoreNames(err.Error(), c.Deps))
	}
	switch v := out.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("result is %v", v)
		}
		return v, nil
	case int:
		return float64(v), nil
	case bool:
		return toF(v), nil
	}
	return 0, fmt.Errorf("result is %T, not a number", out)
}
