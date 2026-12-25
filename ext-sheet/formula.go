package main

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	maxFormulaLen       = 4096
	maxFormulaDepth     = 32
	maxFormulaEvalSteps = 20000
	maxRangeEvalCells   = 20000
)

// Formula error codes aligned with Excel/Univer conventions.
const (
	ErrFormulaDivZero = "#DIV/0!"
	ErrFormulaRef     = "#REF!"
	ErrFormulaName    = "#NAME?"
	ErrFormulaValue   = "#VALUE!"
	ErrFormulaNA      = "#N/A"
	ErrFormulaCycle   = "#CYCLE!"
	ErrFormulaGeneral = "#ERR!"
)

// EvalValue is a typed formula evaluation value.
type EvalValue struct {
	Kind string // "number" | "string" | "bool" | "empty" | "error"
	Num  float64
	Str  string
	Bool bool
	Err  string
	Meta map[string]any // optional live-ref metadata (cached_at, source_uri)
}

func numVal(n float64) EvalValue {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return errVal(ErrFormulaDivZero)
	}
	return EvalValue{Kind: "number", Num: n}
}

func strVal(s string) EvalValue  { return EvalValue{Kind: "string", Str: s} }
func boolVal(b bool) EvalValue   { return EvalValue{Kind: "bool", Bool: b} }
func emptyVal() EvalValue        { return EvalValue{Kind: "empty"} }
func errVal(code string) EvalValue { return EvalValue{Kind: "error", Err: code, Str: code} }

func (v EvalValue) isErr() bool { return v.Kind == "error" }

func (v EvalValue) toNumber() (float64, bool) {
	switch v.Kind {
	case "number":
		return v.Num, true
	case "bool":
		if v.Bool {
			return 1, true
		}
		return 0, true
	case "empty":
		return 0, true
	case "string":
		s := strings.TrimSpace(v.Str)
		if s == "" {
			return 0, true
		}
		s = strings.ReplaceAll(s, ",", "")
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func (v EvalValue) toString() string {
	switch v.Kind {
	case "string":
		return v.Str
	case "number":
		if math.Trunc(v.Num) == v.Num && math.Abs(v.Num) < 1e15 {
			return strconv.FormatInt(int64(v.Num), 10)
		}
		return strconv.FormatFloat(v.Num, 'f', -1, 64)
	case "bool":
		if v.Bool {
			return "TRUE"
		}
		return "FALSE"
	case "error":
		return v.Err
	default:
		return ""
	}
}

func (v EvalValue) toBool() (bool, bool) {
	switch v.Kind {
	case "bool":
		return v.Bool, true
	case "number":
		return v.Num != 0, true
	case "empty":
		return false, true
	case "string":
		u := strings.ToUpper(strings.TrimSpace(v.Str))
		if u == "TRUE" {
			return true, true
		}
		if u == "FALSE" || u == "" {
			return false, true
		}
		return false, false
	default:
		return false, false
	}
}

func (v EvalValue) toCellScalar() (any, int) {
	switch v.Kind {
	case "number":
		return v.Num, CellTypeNumber
	case "bool":
		return v.Bool, CellTypeBoolean
	case "string":
		return v.Str, CellTypeString
	case "error":
		return v.Err, CellTypeString
	default:
		return "", CellTypeString
	}
}

// RecalcReport summarizes a headless workbook recalculation pass.
type RecalcReport struct {
	FormulaCells     int            `json:"formula_cells"`
	EvaluatedCells   int            `json:"evaluated_cells"`
	ErrorCells       int            `json:"error_cells"`
	CircularCells    int            `json:"circular_cells"`
	LiveTableRefs    int            `json:"live_table_refs"`
	RecalculatedAt   string         `json:"recalculated_at"`
	CellErrors       map[string]string `json:"cell_errors,omitempty"`
}

// EvalFormula evaluates a single formula expression in the context of wb and sheetName.
func EvalFormula(wb *WorkbookData, sheetName, formula string, resolver TableRefResolver) EvalValue {
	eng := newFormulaEngine(wb, resolver)
	return eng.evalFormulaString(sheetName, formula)
}

// RecalculateWorkbook evaluates all formula cells in wb in-place, updating cached V/T and live-ref metadata.
func RecalculateWorkbook(wb *WorkbookData, resolver TableRefResolver) *RecalcReport {
	report := &RecalcReport{
		RecalculatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if wb == nil {
		return report
	}
	eng := newFormulaEngine(wb, resolver)

	for _, sh := range wb.OrderedSheets() {
		for rKey, rowMap := range sh.CellData {
			rIdx, err := strconv.Atoi(rKey)
			if err != nil {
				continue
			}
			for cKey, cell := range rowMap {
				if cell == nil || strings.TrimSpace(cell.F) == "" {
					continue
				}
				cIdx, err := strconv.Atoi(cKey)
				if err != nil {
					continue
				}
				report.FormulaCells++
				val := eng.evalCell(sh.Name, rIdx, cIdx)
				report.EvaluatedCells++
				scalar, cellType := val.toCellScalar()
				cell.V = scalar
				cell.T = cellType
				if len(val.Meta) > 0 {
					if cell.Custom == nil {
						cell.Custom = map[string]any{}
					}
					for mk, mv := range val.Meta {
						cell.Custom[mk] = mv
					}
					if _, ok := val.Meta["fdb_table_cached_at"]; ok {
						report.LiveTableRefs++
					}
				}
				if val.isErr() {
					report.ErrorCells++
					if val.Err == ErrFormulaCycle {
						report.CircularCells++
					}
					if report.CellErrors == nil {
						report.CellErrors = map[string]string{}
					}
					report.CellErrors[fmt.Sprintf("%s!%s", sh.Name, FormatA1Ref(rIdx, cIdx))] = val.Err
				}
			}
		}
	}
	return report
}

type cellCoordKey struct {
	sheet string
	row   int
	col   int
}

type formulaEngine struct {
	wb       *WorkbookData
	resolver TableRefResolver
	visiting map[cellCoordKey]bool
	cache    map[cellCoordKey]EvalValue
	steps    int
}

func newFormulaEngine(wb *WorkbookData, resolver TableRefResolver) *formulaEngine {
	return &formulaEngine{
		wb:       wb,
		resolver: resolver,
		visiting: make(map[cellCoordKey]bool),
		cache:    make(map[cellCoordKey]EvalValue),
	}
}

func (e *formulaEngine) evalCell(sheetName string, row, col int) EvalValue {
	sh, ok := e.wb.FindSheet(sheetName)
	if !ok {
		return errVal(ErrFormulaRef)
	}
	key := cellCoordKey{sheet: sh.ID, row: row, col: col}
	if cached, ok := e.cache[key]; ok {
		return cached
	}
	if e.visiting[key] {
		return errVal(ErrFormulaCycle)
	}

	cell := sh.GetCell(row, col)
	if cell == nil {
		return emptyVal()
	}
	if strings.TrimSpace(cell.F) != "" {
		e.visiting[key] = true
		res := e.evalFormulaString(sh.Name, cell.F)
		delete(e.visiting, key)
		e.cache[key] = res
		return res
	}
	res := scalarToEvalValue(cell)
	e.cache[key] = res
	return res
}

func scalarToEvalValue(cell *CellData) EvalValue {
	if cell == nil || cell.V == nil {
		return emptyVal()
	}
	switch v := cell.V.(type) {
	case bool:
		return boolVal(v)
	case int:
		return numVal(float64(v))
	case int64:
		return numVal(float64(v))
	case float64:
		return numVal(v)
	case string:
		if strings.HasPrefix(v, "#") && (v == ErrFormulaDivZero || v == ErrFormulaRef || v == ErrFormulaName || v == ErrFormulaValue || v == ErrFormulaNA || v == ErrFormulaCycle || v == ErrFormulaGeneral) {
			return errVal(v)
		}
		return strVal(v)
	default:
		return strVal(fmt.Sprint(v))
	}
}

func (e *formulaEngine) evalFormulaString(sheetName, formula string) EvalValue {
	expr := strings.TrimSpace(formula)
	expr = strings.TrimPrefix(expr, "=")
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return emptyVal()
	}
	if len(expr) > maxFormulaLen {
		return errVal(ErrFormulaGeneral)
	}
	tokens, err := tokenizeFormula(expr)
	if err != nil {
		return errVal(ErrFormulaValue)
	}
	p := &formulaParser{
		eng:   e,
		sheet: sheetName,
		toks:  tokens,
	}
	val := p.parseComparison(0)
	if p.err != "" {
		return errVal(p.err)
	}
	if p.pos < len(p.toks) && p.toks[p.pos].kind != tokEOF {
		return errVal(ErrFormulaValue)
	}
	return val
}

// --- Lexer ---

type tokKind int

const (
	tokEOF tokKind = iota
	tokNumber
	tokString
	tokIdent
	tokCellRef // A1, Sheet2!B3, 'My Sheet'!$A$1
	tokOp      // +, -, *, /, ^, &, =, <>, !=, <, <=, >, >=
	tokLParen
	tokRParen
	tokComma
	tokColon
)

type formulaToken struct {
	kind tokKind
	text string
}

func tokenizeFormula(src string) ([]formulaToken, error) {
	var toks []formulaToken
	i := 0
	n := len(src)

	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		switch c {
		case '(':
			toks = append(toks, formulaToken{kind: tokLParen, text: "("})
			i++
		case ')':
			toks = append(toks, formulaToken{kind: tokRParen, text: ")"})
			i++
		case ',':
			toks = append(toks, formulaToken{kind: tokComma, text: ","})
			i++
		case ':':
			toks = append(toks, formulaToken{kind: tokColon, text: ":"})
			i++
		case '+', '-', '*', '/', '^', '&':
			toks = append(toks, formulaToken{kind: tokOp, text: string(c)})
			i++
		case '=':
			toks = append(toks, formulaToken{kind: tokOp, text: "="})
			i++
		case '<':
			if i+1 < n && (src[i+1] == '=' || src[i+1] == '>') {
				toks = append(toks, formulaToken{kind: tokOp, text: src[i : i+2]})
				i += 2
			} else {
				toks = append(toks, formulaToken{kind: tokOp, text: "<"})
				i++
			}
		case '>':
			if i+1 < n && src[i+1] == '=' {
				toks = append(toks, formulaToken{kind: tokOp, text: ">="})
				i += 2
			} else {
				toks = append(toks, formulaToken{kind: tokOp, text: ">"})
				i++
			}
		case '!':
			if i+1 < n && src[i+1] == '=' {
				toks = append(toks, formulaToken{kind: tokOp, text: "!="})
				i += 2
			} else {
				return nil, errors.New("unexpected !")
			}
		case '"':
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				if src[i] == '"' {
					if i+1 < n && src[i+1] == '"' {
						sb.WriteByte('"')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				sb.WriteByte(src[i])
				i++
			}
			if !closed {
				return nil, errors.New("unterminated string literal")
			}
			toks = append(toks, formulaToken{kind: tokString, text: sb.String()})
		case '\'':
			// Quoted sheet reference like 'Q4 预算'!$B$2
			start := i
			i++
			for i < n {
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			if i >= n || src[i] != '!' {
				return nil, errors.New("expected ! after quoted sheet name")
			}
			i++ // consume !
			for i < n && (src[i] == '$' || (src[i] >= 'A' && src[i] <= 'Z') || (src[i] >= 'a' && src[i] <= 'z') || (src[i] >= '0' && src[i] <= '9')) {
				i++
			}
			toks = append(toks, formulaToken{kind: tokCellRef, text: src[start:i]})
		default:
			if (c >= '0' && c <= '9') || (c == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9') {
				start := i
				for i < n && ((src[i] >= '0' && src[i] <= '9') || src[i] == '.') {
					i++
				}
				if i < n && (src[i] == 'e' || src[i] == 'E') {
					i++
					if i < n && (src[i] == '+' || src[i] == '-') {
						i++
					}
					for i < n && src[i] >= '0' && src[i] <= '9' {
						i++
					}
				}
				if i < n && src[i] == '%' {
					numStr := src[start:i]
					i++
					f, err := strconv.ParseFloat(numStr, 64)
					if err != nil {
						return nil, err
					}
					toks = append(toks, formulaToken{kind: tokNumber, text: strconv.FormatFloat(f/100.0, 'f', -1, 64)})
					continue
				}
				toks = append(toks, formulaToken{kind: tokNumber, text: src[start:i]})
				continue
			}

			// Identifier, function name, boolean, or cell/sheet reference.
			if c == '$' || c == '_' || unicode.IsLetter(rune(c)) || c >= 0x80 {
				start := i
				for i < n {
					ch := src[i]
					if ch == '$' || ch == '_' || ch == '.' || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch >= 0x80 {
						i++
						continue
					}
					if ch == '!' {
						i++
						for i < n && (src[i] == '$' || (src[i] >= 'A' && src[i] <= 'Z') || (src[i] >= 'a' && src[i] <= 'z') || (src[i] >= '0' && src[i] <= '9')) {
							i++
						}
						break
					}
					break
				}
				word := src[start:i]
				if strings.Contains(word, "!") || isA1RefToken(word) {
					toks = append(toks, formulaToken{kind: tokCellRef, text: word})
				} else {
					toks = append(toks, formulaToken{kind: tokIdent, text: word})
				}
				continue
			}
			return nil, fmt.Errorf("unexpected character %q", c)
		}
	}
	toks = append(toks, formulaToken{kind: tokEOF})
	return toks, nil
}

func isA1RefToken(word string) bool {
	if _, _, err := ParseA1Ref(word); err == nil {
		return true
	}
	return false
}

// --- Recursive Descent Parser & Evaluator ---

type formulaArg struct {
	isRange bool
	sheet   string
	r1, c1  int
	r2, c2  int
	val     EvalValue
}

type formulaParser struct {
	eng   *formulaEngine
	sheet string
	toks  []formulaToken
	pos   int
	err   string
}

func (p *formulaParser) peek() formulaToken {
	if p.pos >= len(p.toks) {
		return formulaToken{kind: tokEOF}
	}
	return p.toks[p.pos]
}

func (p *formulaParser) next() formulaToken {
	t := p.peek()
	if p.pos < len(p.toks) {
		p.pos++
	}
	return t
}

func (p *formulaParser) step(depth int) bool {
	if depth > maxFormulaDepth {
		p.err = ErrFormulaGeneral
		return false
	}
	p.eng.steps++
	if p.eng.steps > maxFormulaEvalSteps {
		p.err = ErrFormulaGeneral
		return false
	}
	return true
}

func (p *formulaParser) parseComparison(depth int) EvalValue {
	if !p.step(depth) {
		return errVal(p.err)
	}
	left := p.parseConcat(depth + 1)
	for {
		tok := p.peek()
		if tok.kind != tokOp || (tok.text != "=" && tok.text != "<>" && tok.text != "!=" && tok.text != "<" && tok.text != "<=" && tok.text != ">" && tok.text != ">=") {
			break
		}
		p.next()
		right := p.parseConcat(depth + 1)
		left = evalCompare(tok.text, left, right)
	}
	return left
}

func (p *formulaParser) parseConcat(depth int) EvalValue {
	if !p.step(depth) {
		return errVal(p.err)
	}
	left := p.parseAddSub(depth + 1)
	for p.peek().kind == tokOp && p.peek().text == "&" {
		p.next()
		right := p.parseAddSub(depth + 1)
		if left.isErr() {
			return left
		}
		if right.isErr() {
			return right
		}
		left = strVal(left.toString() + right.toString())
	}
	return left
}

func (p *formulaParser) parseAddSub(depth int) EvalValue {
	if !p.step(depth) {
		return errVal(p.err)
	}
	left := p.parseMulDiv(depth + 1)
	for p.peek().kind == tokOp && (p.peek().text == "+" || p.peek().text == "-") {
		op := p.next().text
		right := p.parseMulDiv(depth + 1)
		left = evalBinaryMath(op, left, right)
	}
	return left
}

func (p *formulaParser) parseMulDiv(depth int) EvalValue {
	if !p.step(depth) {
		return errVal(p.err)
	}
	left := p.parsePower(depth + 1)
	for p.peek().kind == tokOp && (p.peek().text == "*" || p.peek().text == "/") {
		op := p.next().text
		right := p.parsePower(depth + 1)
		left = evalBinaryMath(op, left, right)
	}
	return left
}

func (p *formulaParser) parsePower(depth int) EvalValue {
	if !p.step(depth) {
		return errVal(p.err)
	}
	left := p.parseUnary(depth + 1)
	if p.peek().kind == tokOp && p.peek().text == "^" {
		p.next()
		right := p.parsePower(depth + 1)
		return evalBinaryMath("^", left, right)
	}
	return left
}

func (p *formulaParser) parseUnary(depth int) EvalValue {
	if !p.step(depth) {
		return errVal(p.err)
	}
	if p.peek().kind == tokOp && (p.peek().text == "+" || p.peek().text == "-") {
		op := p.next().text
		v := p.parseUnary(depth + 1)
		if v.isErr() {
			return v
		}
		n, ok := v.toNumber()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		if op == "-" {
			return numVal(-n)
		}
		return numVal(n)
	}
	return p.parsePrimary(depth + 1)
}

func (p *formulaParser) parsePrimary(depth int) EvalValue {
	if !p.step(depth) {
		return errVal(p.err)
	}
	tok := p.peek()
	switch tok.kind {
	case tokNumber:
		p.next()
		f, err := strconv.ParseFloat(tok.text, 64)
		if err != nil {
			return errVal(ErrFormulaValue)
		}
		return numVal(f)
	case tokString:
		p.next()
		return strVal(tok.text)
	case tokLParen:
		p.next()
		v := p.parseComparison(depth + 1)
		if p.peek().kind != tokRParen {
			p.err = ErrFormulaValue
			return errVal(ErrFormulaValue)
		}
		p.next()
		return v
	case tokCellRef:
		p.next()
		shName, r, c, err := parseSheetQualifiedRef(p.sheet, tok.text)
		if err != nil {
			return errVal(ErrFormulaRef)
		}
		return p.eng.evalCell(shName, r, c)
	case tokIdent:
		p.next()
		upper := strings.ToUpper(tok.text)
		if p.peek().kind == tokLParen {
			return p.parseFunctionCall(upper, depth+1)
		}
		if upper == "TRUE" {
			return boolVal(true)
		}
		if upper == "FALSE" {
			return boolVal(false)
		}
		return errVal(ErrFormulaName)
	default:
		p.err = ErrFormulaValue
		return errVal(ErrFormulaValue)
	}
}

func (p *formulaParser) parseFunctionCall(name string, depth int) EvalValue {
	p.next() // consume '('
	args := make([]formulaArg, 0, 4)
	if p.peek().kind != tokRParen {
		for {
			arg := p.parseFunctionArg(depth + 1)
			args = append(args, arg)
			if p.peek().kind == tokComma {
				p.next()
				continue
			}
			break
		}
	}
	if p.peek().kind != tokRParen {
		p.err = ErrFormulaValue
		return errVal(ErrFormulaValue)
	}
	p.next() // consume ')'
	return p.evalFunction(name, args)
}

func (p *formulaParser) parseFunctionArg(depth int) formulaArg {
	// Detect cell range: CellRef ':' CellRef
	if p.peek().kind == tokCellRef && p.pos+2 < len(p.toks) &&
		p.toks[p.pos+1].kind == tokColon && p.toks[p.pos+2].kind == tokCellRef {
		startTok := p.next()
		p.next() // ':'
		endTok := p.next()
		sh1, r1, c1, err1 := parseSheetQualifiedRef(p.sheet, startTok.text)
		sh2, r2, c2, err2 := parseSheetQualifiedRef(sh1, endTok.text)
		if err1 != nil || err2 != nil {
			return formulaArg{val: errVal(ErrFormulaRef)}
		}
		if r1 > r2 {
			r1, r2 = r2, r1
		}
		if c1 > c2 {
			c1, c2 = c2, c1
		}
		return formulaArg{
			isRange: true,
			sheet:   sh2,
			r1:      r1,
			c1:      c1,
			r2:      r2,
			c2:      c2,
		}
	}
	return formulaArg{val: p.parseComparison(depth + 1)}
}

func parseSheetQualifiedRef(defaultSheet, raw string) (string, int, int, error) {
	sheet := defaultSheet
	cellPart := raw
	if idx := strings.LastIndex(raw, "!"); idx >= 0 {
		sheetPart := strings.TrimSpace(raw[:idx])
		cellPart = strings.TrimSpace(raw[idx+1:])
		if strings.HasPrefix(sheetPart, "'") && strings.HasSuffix(sheetPart, "'") && len(sheetPart) >= 2 {
			sheetPart = strings.ReplaceAll(sheetPart[1:len(sheetPart)-1], "''", "'")
		}
		if sheetPart != "" {
			sheet = sheetPart
		}
	}
	r, c, err := ParseA1Ref(cellPart)
	if err != nil {
		return "", -1, -1, err
	}
	return sheet, r, c, nil
}

func (p *formulaParser) collectValues(args []formulaArg) ([]EvalValue, *EvalValue) {
	out := make([]EvalValue, 0, len(args))
	for _, a := range args {
		if a.isRange {
			cells := (a.r2 - a.r1 + 1) * (a.c2 - a.c1 + 1)
			if cells > maxRangeEvalCells {
				ev := errVal(ErrFormulaGeneral)
				return nil, &ev
			}
			for r := a.r1; r <= a.r2; r++ {
				for c := a.c1; c <= a.c2; c++ {
					v := p.eng.evalCell(a.sheet, r, c)
					if v.isErr() {
						return nil, &v
					}
					out = append(out, v)
				}
			}
		} else {
			if a.val.isErr() {
				return nil, &a.val
			}
			out = append(out, a.val)
		}
	}
	return out, nil
}

func (p *formulaParser) evalFunction(name string, args []formulaArg) EvalValue {
	switch name {
	case "SUM":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		sum := 0.0
		for _, v := range vals {
			if v.Kind == "number" {
				sum += v.Num
			}
		}
		return numVal(sum)

	case "AVERAGE", "AVG":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		sum := 0.0
		cnt := 0
		for _, v := range vals {
			if v.Kind == "number" {
				sum += v.Num
				cnt++
			}
		}
		if cnt == 0 {
			return errVal(ErrFormulaDivZero)
		}
		return numVal(sum / float64(cnt))

	case "COUNT":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		cnt := 0
		for _, v := range vals {
			if v.Kind == "number" {
				cnt++
			}
		}
		return numVal(float64(cnt))

	case "COUNTA":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		cnt := 0
		for _, v := range vals {
			if v.Kind != "empty" && !(v.Kind == "string" && v.Str == "") {
				cnt++
			}
		}
		return numVal(float64(cnt))

	case "MIN":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		found := false
		minV := 0.0
		for _, v := range vals {
			if v.Kind == "number" {
				if !found || v.Num < minV {
					minV = v.Num
					found = true
				}
			}
		}
		return numVal(minV)

	case "MAX":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		found := false
		maxV := 0.0
		for _, v := range vals {
			if v.Kind == "number" {
				if !found || v.Num > maxV {
					maxV = v.Num
					found = true
				}
			}
		}
		return numVal(maxV)

	case "IF":
		if len(args) < 2 || len(args) > 3 {
			return errVal(ErrFormulaValue)
		}
		cond := args[0].val
		if cond.isErr() {
			return cond
		}
		b, ok := cond.toBool()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		if b {
			return args[1].val
		}
		if len(args) == 3 {
			return args[2].val
		}
		return boolVal(false)

	case "IFERROR":
		if len(args) != 2 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[1].val
		}
		return args[0].val

	case "AND":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		for _, v := range vals {
			if v.Kind == "empty" {
				continue
			}
			b, ok := v.toBool()
			if !ok {
				return errVal(ErrFormulaValue)
			}
			if !b {
				return boolVal(false)
			}
		}
		return boolVal(true)

	case "OR":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		for _, v := range vals {
			if v.Kind == "empty" {
				continue
			}
			b, ok := v.toBool()
			if !ok {
				return errVal(ErrFormulaValue)
			}
			if b {
				return boolVal(true)
			}
		}
		return boolVal(false)

	case "NOT":
		if len(args) != 1 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		b, ok := args[0].val.toBool()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		return boolVal(!b)

	case "ROUND":
		if len(args) < 1 || len(args) > 2 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		n, ok := args[0].val.toNumber()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		digits := 0.0
		if len(args) == 2 {
			if args[1].val.isErr() {
				return args[1].val
			}
			d, ok := args[1].val.toNumber()
			if !ok {
				return errVal(ErrFormulaValue)
			}
			digits = math.Trunc(d)
		}
		factor := math.Pow(10, digits)
		return numVal(math.Round(n*factor) / factor)

	case "ABS":
		if len(args) != 1 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		n, ok := args[0].val.toNumber()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		return numVal(math.Abs(n))

	case "INT", "FLOOR":
		if len(args) < 1 || len(args) > 2 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		n, ok := args[0].val.toNumber()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		return numVal(math.Floor(n))

	case "CEILING":
		if len(args) < 1 || len(args) > 2 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		n, ok := args[0].val.toNumber()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		return numVal(math.Ceil(n))

	case "CONCAT", "CONCATENATE":
		vals, errV := p.collectValues(args)
		if errV != nil {
			return *errV
		}
		var sb strings.Builder
		for _, v := range vals {
			sb.WriteString(v.toString())
			if sb.Len() > 65536 {
				return errVal(ErrFormulaValue)
			}
		}
		return strVal(sb.String())

	case "LEN":
		if len(args) != 1 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		return numVal(float64(len([]rune(args[0].val.toString()))))

	case "UPPER":
		if len(args) != 1 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		return strVal(strings.ToUpper(args[0].val.toString()))

	case "LOWER":
		if len(args) != 1 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		return strVal(strings.ToLower(args[0].val.toString()))

	case "TRIM":
		if len(args) != 1 {
			return errVal(ErrFormulaValue)
		}
		if args[0].val.isErr() {
			return args[0].val
		}
		return strVal(strings.TrimSpace(args[0].val.toString()))

	case "SUMIF":
		return p.evalSumIf(args)

	case "VLOOKUP":
		return p.evalVLookup(args)

	case "FDB_TABLE":
		return p.evalFDBTable(args)

	default:
		return errVal(ErrFormulaName)
	}
}

func (p *formulaParser) evalSumIf(args []formulaArg) EvalValue {
	if len(args) < 2 || len(args) > 3 {
		return errVal(ErrFormulaValue)
	}
	critRange := args[0]
	if !critRange.isRange {
		return errVal(ErrFormulaValue)
	}
	criteria := args[1].val
	if criteria.isErr() {
		return criteria
	}
	sumRange := critRange
	if len(args) == 3 {
		if !args[2].isRange {
			return errVal(ErrFormulaValue)
		}
		sumRange = args[2]
	}

	rows := critRange.r2 - critRange.r1 + 1
	cols := critRange.c2 - critRange.c1 + 1
	if rows*cols > maxRangeEvalCells {
		return errVal(ErrFormulaGeneral)
	}

	total := 0.0
	for dr := 0; dr < rows; dr++ {
		for dc := 0; dc < cols; dc++ {
			cv := p.eng.evalCell(critRange.sheet, critRange.r1+dr, critRange.c1+dc)
			if cv.isErr() {
				continue
			}
			if matchesExcelCriteria(cv, criteria) {
				sv := p.eng.evalCell(sumRange.sheet, sumRange.r1+dr, sumRange.c1+dc)
				if sv.isErr() {
					return sv
				}
				if sv.Kind == "number" {
					total += sv.Num
				}
			}
		}
	}
	return numVal(total)
}

func matchesExcelCriteria(val, criteria EvalValue) bool {
	if criteria.Kind == "number" {
		if n, ok := val.toNumber(); ok && val.Kind == "number" {
			return math.Abs(n-criteria.Num) < 1e-9
		}
		return false
	}
	if criteria.Kind == "bool" {
		b, ok := val.toBool()
		return ok && b == criteria.Bool
	}
	cs := strings.TrimSpace(criteria.toString())
	for _, op := range []string{"<>", "!=", ">=", "<=", ">", "<", "="} {
		if strings.HasPrefix(cs, op) {
			rhsStr := strings.TrimSpace(cs[len(op):])
			var rhs EvalValue
			if f, err := strconv.ParseFloat(rhsStr, 64); err == nil {
				rhs = numVal(f)
			} else {
				rhs = strVal(rhsStr)
			}
			res := evalCompare(op, val, rhs)
			return res.Kind == "bool" && res.Bool
		}
	}
	if f, err := strconv.ParseFloat(cs, 64); err == nil && val.Kind == "number" {
		return math.Abs(val.Num-f) < 1e-9
	}
	return strings.EqualFold(strings.TrimSpace(val.toString()), cs)
}

func (p *formulaParser) evalVLookup(args []formulaArg) EvalValue {
	if len(args) < 3 || len(args) > 4 {
		return errVal(ErrFormulaValue)
	}
	lookup := args[0].val
	if lookup.isErr() {
		return lookup
	}
	tbl := args[1]
	if !tbl.isRange {
		return errVal(ErrFormulaValue)
	}
	if args[2].val.isErr() {
		return args[2].val
	}
	colIdxF, ok := args[2].val.toNumber()
	if !ok {
		return errVal(ErrFormulaValue)
	}
	colIdx := int(math.Trunc(colIdxF))
	width := tbl.c2 - tbl.c1 + 1
	if colIdx < 1 || colIdx > width {
		return errVal(ErrFormulaRef)
	}
	approx := true
	if len(args) == 4 {
		if args[3].val.isErr() {
			return args[3].val
		}
		b, ok := args[3].val.toBool()
		if !ok {
			return errVal(ErrFormulaValue)
		}
		approx = b
	}

	if !approx {
		for r := tbl.r1; r <= tbl.r2; r++ {
			kv := p.eng.evalCell(tbl.sheet, r, tbl.c1)
			if kv.isErr() {
				continue
			}
			eq := evalCompare("=", kv, lookup)
			if eq.Kind == "bool" && eq.Bool {
				return p.eng.evalCell(tbl.sheet, r, tbl.c1+colIdx-1)
			}
		}
		return errVal(ErrFormulaNA)
	}

	// Approximate match (assumes ascending sorted first column).
	matchedRow := -1
	for r := tbl.r1; r <= tbl.r2; r++ {
		kv := p.eng.evalCell(tbl.sheet, r, tbl.c1)
		if kv.isErr() || kv.Kind == "empty" {
			continue
		}
		le := evalCompare("<=", kv, lookup)
		if le.Kind == "bool" && le.Bool {
			matchedRow = r
		} else {
			break
		}
	}
	if matchedRow < 0 {
		return errVal(ErrFormulaNA)
	}
	return p.eng.evalCell(tbl.sheet, matchedRow, tbl.c1+colIdx-1)
}

func (p *formulaParser) evalFDBTable(args []formulaArg) EvalValue {
	if len(args) < 3 || len(args) > 4 {
		return errVal(ErrFormulaValue)
	}
	for i := range args {
		if args[i].isRange {
			return errVal(ErrFormulaValue)
		}
		if args[i].val.isErr() {
			return args[i].val
		}
	}
	tableSlug := strings.TrimSpace(args[0].val.toString())
	agg := strings.TrimSpace(args[1].val.toString())
	field := strings.TrimSpace(args[2].val.toString())
	filter := ""
	if len(args) == 4 {
		filter = strings.TrimSpace(args[3].val.toString())
	}

	call, err := ParseFDBTableCall(tableSlug, agg, field, filter)
	if err != nil {
		return errVal(ErrFormulaValue)
	}
	if p.eng.resolver == nil {
		return errVal(ErrFormulaNA)
	}
	spaceSlug := "default"
	if p.eng.wb != nil && p.eng.wb.Meta != nil && strings.TrimSpace(p.eng.wb.Meta.SpaceSlug) != "" {
		spaceSlug = p.eng.wb.Meta.SpaceSlug
	}
	res, err := p.eng.resolver.ResolveTableRef(spaceSlug, call)
	if err != nil {
		return errVal(ErrFormulaNA)
	}
	ev := anyToEvalValue(res.Value)
	ev.Meta = map[string]any{
		"fdb_table_slug":      call.Table,
		"fdb_table_agg":       call.Agg,
		"fdb_table_field":     call.Field,
		"fdb_table_filter":    call.FilterRaw,
		"fdb_table_cached_at": res.CachedAt,
		"fdb_table_uri":       res.SourceURI,
		"fdb_table_rows":      res.MatchedRows,
	}
	return ev
}

func anyToEvalValue(v any) EvalValue {
	switch x := v.(type) {
	case nil:
		return emptyVal()
	case bool:
		return boolVal(x)
	case int:
		return numVal(float64(x))
	case int64:
		return numVal(float64(x))
	case float64:
		return numVal(x)
	case string:
		return strVal(x)
	default:
		return strVal(fmt.Sprint(x))
	}
}

func evalBinaryMath(op string, a, b EvalValue) EvalValue {
	if a.isErr() {
		return a
	}
	if b.isErr() {
		return b
	}
	na, oka := a.toNumber()
	nb, okb := b.toNumber()
	if !oka || !okb {
		return errVal(ErrFormulaValue)
	}
	switch op {
	case "+":
		return numVal(na + nb)
	case "-":
		return numVal(na - nb)
	case "*":
		return numVal(na * nb)
	case "/":
		if nb == 0 {
			return errVal(ErrFormulaDivZero)
		}
		return numVal(na / nb)
	case "^":
		return numVal(math.Pow(na, nb))
	default:
		return errVal(ErrFormulaValue)
	}
}

func evalCompare(op string, a, b EvalValue) EvalValue {
	if a.isErr() {
		return a
	}
	if b.isErr() {
		return b
	}
	var cmp int
	na, oka := a.toNumber()
	nb, okb := b.toNumber()
	if (a.Kind == "number" || a.Kind == "empty") && (b.Kind == "number" || b.Kind == "empty") && oka && okb {
		switch {
		case math.Abs(na-nb) < 1e-9:
			cmp = 0
		case na < nb:
			cmp = -1
		default:
			cmp = 1
		}
	} else if a.Kind == "bool" && b.Kind == "bool" {
		switch {
		case a.Bool == b.Bool:
			cmp = 0
		case !a.Bool && b.Bool:
			cmp = -1
		default:
			cmp = 1
		}
	} else {
		sa := strings.ToLower(a.toString())
		sb := strings.ToLower(b.toString())
		cmp = strings.Compare(sa, sb)
	}

	switch op {
	case "=":
		return boolVal(cmp == 0)
	case "<>", "!=":
		return boolVal(cmp != 0)
	case "<":
		return boolVal(cmp < 0)
	case "<=":
		return boolVal(cmp <= 0)
	case ">":
		return boolVal(cmp > 0)
	case ">=":
		return boolVal(cmp >= 0)
	default:
		return errVal(ErrFormulaValue)
	}
}
