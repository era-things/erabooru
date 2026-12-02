package search

import (
	"fmt"
	"strconv"
	"strings"

	"era/booru/internal/config"
)

type clause struct {
	field    string
	op       string
	value    string
	negative bool
}

// WhereSQL compiles the small search language to a parameterized SQL expression
// evaluated inside a single statement. Contradictory tag filters compile to FALSE.
// The media table must be aliased as m.
func WhereSQL(expr string, firstArg int) (string, []any) {
	clauses := parseClauses(expr)
	parts := make([]string, 0, len(clauses))
	args := make([]any, 0, len(clauses))
	pos := make(map[string]bool)
	neg := make(map[string]bool)

	for _, c := range clauses {
		if c.field == "" && c.value != "" {
			if c.negative {
				neg[c.value] = true
			} else {
				pos[c.value] = true
			}
			if pos[c.value] && neg[c.value] {
				return "FALSE", nil
			}
		}

		part, value, ok := sqlForClause(c, firstArg+len(args))
		if !ok {
			continue
		}
		if c.negative {
			part = "NOT (" + part + ")"
		}
		parts = append(parts, part)
		args = append(args, value)
	}
	return strings.Join(parts, " AND "), args
}

func parseClauses(expr string) []clause {
	tokens := strings.Fields(expr)
	clauses := make([]clause, 0, len(tokens))
	for _, token := range tokens {
		negative := strings.HasPrefix(token, "-")
		token = strings.TrimPrefix(token, "-")
		if token == "" {
			continue
		}
		field, op, value := splitToken(token)
		if field == "" {
			value = token
		}
		clauses = append(clauses, clause{field: strings.ToLower(field), op: op, value: value, negative: negative})
	}
	return clauses
}

func splitToken(token string) (field, op, value string) {
	for _, candidate := range []string{"<=", ">=", "<", ">", "="} {
		if idx := strings.Index(token, candidate); idx > 0 {
			return token[:idx], candidate, token[idx+len(candidate):]
		}
	}
	return "", "", ""
}

func sqlForClause(c clause, arg int) (string, any, bool) {
	if c.value == "" {
		return "", nil, false
	}
	placeholder := fmt.Sprintf("$%d", arg)
	if c.field == "" {
		return `EXISTS (SELECT 1 FROM media_tag mt WHERE mt.media_id = m.id AND mt.tag_id = (SELECT id FROM tag WHERE name = ` + placeholder + `))`, c.value, true
	}
	switch c.field {
	case "format":
		return "m.format = " + placeholder, strings.ToLower(c.value), c.op == "="
	case "type":
		if c.op != "=" {
			return "", nil, false
		}
		switch strings.ToLower(c.value) {
		case "image":
			return "m.format = ANY(" + placeholder + ")", config.ImageFormatSlice(), true
		case "video":
			return "m.format = ANY(" + placeholder + ")", config.VideoFormatSlice(), true
		}
	case "width", "height", "duration":
		value, err := strconv.Atoi(c.value)
		if err != nil || !validOperator(c.op) {
			return "", nil, false
		}
		return "m." + c.field + " " + c.op + " " + placeholder, value, true
	}
	return "", nil, false
}

func validOperator(op string) bool {
	switch op {
	case "=", ">", ">=", "<", "<=":
		return true
	default:
		return false
	}
}
