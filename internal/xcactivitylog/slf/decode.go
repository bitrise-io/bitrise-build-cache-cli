package slf

import (
	"errors"
	"fmt"
)

// ErrLayout wraps Decode's errors for tokens out of the section layout; tokenizer errors pass through unwrapped.
var ErrLayout = errors.New("slf: unexpected layout")

// Log is a decoded SLF body.
type Log struct {
	Version  int64
	Sections []Section
}

// Section is one activity log section, its subsections in Children; Started and Stopped are CF absolute times.
type Section struct {
	Class     string
	Type      int64
	Domain    string
	Title     string
	Signature string
	Started   float64
	Stopped   float64
	Children  []Section
	Text      string
	Messages  []Message
	// Ints are the 3 or 4 ints after Messages, as written.
	Ints             []int64
	Subtitle         string
	Location         *DocumentLocation
	CommandDetail    string
	UniqueID         string
	ResultString     string
	XCBuildSignature string
	Attachments      []Attachment
	// Trailing is the 0 or 1 int after Attachments.
	Trailing []int64
	UnitTest *UnitTest
}

// UnitTest is what an IDEActivityLogUnitTestSection writes after its Trailing.
type UnitTest struct {
	TestsPassed           string
	Duration              string
	Summary               string
	SuiteName             string
	TestName              string
	PerformanceTestOutput string
}

// Decode reads body's version and its top-level sections until EOF.
func Decode(body []byte) (Log, error) {
	rd, err := NewReader(body)
	if err != nil {
		return Log{}, err
	}

	d := &decoder{rd: rd, pool: []string{""}}

	version, err := d.int("log version")
	if err != nil {
		return Log{}, err
	}

	log := Log{Version: version}
	for {
		_, ok, err := d.peek()
		if err != nil {
			return Log{}, err
		}
		if !ok {
			return log, nil
		}

		s, err := d.section()
		if err != nil {
			return Log{}, err
		}
		log.Sections = append(log.Sections, s)
	}
}

// Private — decoder

// maxDepth bounds section and sub-message nesting together; real logs reach 3.
const maxDepth = 64

// maxPostMessageInts is one past the most ints a section writes after its messages.
const maxPostMessageInts = 5

const unitTestSectionClass = "IDEActivityLogUnitTestSection"

type decoder struct {
	rd *Reader
	// pool is the class pool; index 0 is nil.
	pool []string

	buffered bool
	tok      Token
	tokPos   int

	depth int

	shape     intShape
	haveShape bool
}

// intShape is how many status and trailing ints a section writes.
type intShape struct{ status, trailing int }

// fill buffers the next token past any class declarations; false at EOF.
func (d *decoder) fill() (bool, error) {
	for !d.buffered {
		if d.rd.AtEOF() {
			return false, nil
		}

		pos := d.rd.pos
		tok, err := d.rd.Next()
		if err != nil {
			return false, err
		}

		if tok.Kind == KindClassName {
			d.pool = append(d.pool, tok.Str)

			continue
		}

		d.tok, d.tokPos, d.buffered = tok, pos, true
	}

	return true, nil
}

func (d *decoder) peek() (Token, bool, error) {
	ok, err := d.fill()

	return d.tok, ok, err
}

// next returns the next token and its offset; EOF is a layout error, since what wants a token is mid-record.
func (d *decoder) next(what string) (Token, int, error) {
	ok, err := d.fill()
	if err != nil {
		return Token{}, 0, err
	}
	if !ok {
		return Token{}, 0, fmt.Errorf("%w at %d: %s: got EOF", ErrLayout, d.rd.pos, what)
	}

	d.buffered = false

	return d.tok, d.tokPos, nil
}

// offset is where the next token starts, for errors.
func (d *decoder) offset() int {
	if d.buffered {
		return d.tokPos
	}

	return d.rd.pos
}

func (d *decoder) peekIsInt() (bool, error) {
	tok, ok, err := d.peek()

	return ok && tok.Kind == KindInt, err
}

func wantErr(pos int, what, want string, got Token) error {
	return fmt.Errorf("%w at %d: %s: want %s, got %s", ErrLayout, pos, what, want, kindName(got.Kind))
}

func (d *decoder) int(what string) (int64, error) {
	tok, pos, err := d.next(what)
	if err != nil {
		return 0, err
	}
	if tok.Kind != KindInt {
		return 0, wantErr(pos, what, "int", tok)
	}

	return tok.Int, nil
}

func (d *decoder) double(what string) (float64, error) {
	tok, pos, err := d.next(what)
	if err != nil {
		return 0, err
	}
	if tok.Kind != KindDouble {
		return 0, wantErr(pos, what, "double", tok)
	}

	return tok.Float, nil
}

// str reads a string; nil reads as empty.
func (d *decoder) str(what string) (string, error) {
	tok, pos, err := d.next(what)
	if err != nil {
		return "", err
	}

	if tok.Kind != KindString && tok.Kind != KindNil {
		return "", wantErr(pos, what, "string", tok)
	}

	return tok.Str, nil
}

// field is a string field strs reads into dst.
type field struct {
	name string
	dst  *string
}

// strs reads one string per field, naming the field as class's on error.
func (d *decoder) strs(class string, fields ...field) error {
	for _, f := range fields {
		s, err := d.str(class + " " + f.name)
		if err != nil {
			return err
		}
		*f.dst = s
	}

	return nil
}

// payload reads a JSON attachment payload; nil reads as empty.
func (d *decoder) payload(what string) (string, error) {
	tok, pos, err := d.next(what)
	if err != nil {
		return "", err
	}

	if tok.Kind != KindJSONAttachment && tok.Kind != KindNil {
		return "", wantErr(pos, what, "JSON", tok)
	}

	return tok.Str, nil
}

// list reads a list header; nil reads as empty.
func (d *decoder) list(what string) (int64, error) {
	tok, pos, err := d.next(what)
	if err != nil {
		return 0, err
	}

	switch {
	case tok.Kind == KindNil:
		return 0, nil
	case tok.Kind != KindListHeader:
		return 0, wantErr(pos, what, "list", tok)
	case tok.Int < 0:
		return 0, fmt.Errorf("%w at %d: %s: list length out of range", ErrLayout, pos, what)
	default:
		return tok.Int, nil
	}
}

// class reads a class reference; a nil one reads as empty when optional.
func (d *decoder) class(what string, optional bool) (string, error) {
	tok, pos, err := d.next(what)
	if err != nil {
		return "", err
	}

	switch {
	case tok.Kind == KindNil, tok.Kind == KindClassRef && tok.Int == 0:
		if optional {
			return "", nil
		}

		return "", fmt.Errorf("%w at %d: %s: want class, got nil", ErrLayout, pos, what)
	case tok.Kind != KindClassRef:
		return "", wantErr(pos, what, "class", tok)
	case tok.Int < 0 || tok.Int >= int64(len(d.pool)):
		return "", fmt.Errorf("%w at %d: %s: class %d not declared", ErrLayout, pos, what, tok.Int)
	default:
		return d.pool[tok.Int], nil
	}
}

func (d *decoder) enter(pos int) error {
	d.depth++
	if d.depth > maxDepth {
		return fmt.Errorf("%w at %d: nested deeper than %d", ErrLayout, pos, maxDepth)
	}

	return nil
}

func (d *decoder) leave() { d.depth-- }

func isSectionClass(class string) bool {
	switch class {
	case "IDEActivityLogSection", "IDEActivityLogCommandInvocationSection", "IDECommandLineBuildLog",
		"IDEActivityLogMajorGroupSection", unitTestSectionClass:
		return true
	default:
		return false
	}
}

// Private — sections

func (d *decoder) section() (Section, error) {
	pos := d.offset()
	if err := d.enter(pos); err != nil {
		return Section{}, err
	}
	defer d.leave()

	class, err := d.class("section", false)
	if err != nil {
		return Section{}, err
	}
	if !isSectionClass(class) {
		return Section{}, fmt.Errorf("%w at %d: section: unknown class %q", ErrLayout, pos, class)
	}

	s := Section{Class: class}
	if err := d.sectionHeader(&s); err != nil {
		return Section{}, err
	}
	if s.Children, err = listOf(d, class+" subsections", d.section); err != nil {
		return Section{}, err
	}
	if err := d.sectionTail(&s); err != nil {
		return Section{}, err
	}

	return s, nil
}

func (d *decoder) sectionHeader(s *Section) error {
	var err error
	if s.Type, err = d.int(s.Class + " type"); err != nil {
		return err
	}
	if err := d.strs(s.Class, field{"domain", &s.Domain}, field{"title", &s.Title}, field{"signature", &s.Signature}); err != nil {
		return err
	}
	if s.Started, err = d.double(s.Class + " started"); err != nil {
		return err
	}
	s.Stopped, err = d.double(s.Class + " stopped")

	return err
}

// listOf reads a list of elements read by read.
func listOf[T any](d *decoder, what string, read func() (T, error)) ([]T, error) {
	n, err := d.list(what)
	if err != nil {
		return nil, err
	}

	var elems []T //nolint:prealloc // the count is the log's, so a corrupt one must not allocate
	for range n {
		elem, err := read()
		if err != nil {
			return nil, err
		}
		elems = append(elems, elem)
	}

	return elems, nil
}

func (d *decoder) sectionTail(s *Section) error {
	var err error
	if s.Text, err = d.str(s.Class + " text"); err != nil {
		return err
	}
	if s.Messages, err = listOf(d, s.Class+" messages", d.message); err != nil {
		return err
	}
	if s.Ints, err = d.postMessageInts(s.Class); err != nil {
		return err
	}
	if s.Subtitle, err = d.str(s.Class + " subtitle"); err != nil {
		return err
	}
	if s.Location, err = d.location(s.Class + " location"); err != nil {
		return err
	}
	err = d.strs(s.Class, field{"command detail", &s.CommandDetail}, field{"unique id", &s.UniqueID},
		field{"result", &s.ResultString}, field{"xcbuildSignature", &s.XCBuildSignature})
	if err != nil {
		return err
	}
	if s.Attachments, err = listOf(d, s.Class+" attachments", d.attachment); err != nil {
		return err
	}
	if s.Trailing, err = d.trailing(s.Class); err != nil {
		return err
	}
	if err := d.sameShape(s); err != nil {
		return err
	}
	if s.Class == unitTestSectionClass {
		s.UnitTest, err = d.unitTest()
	}

	return err
}

// postMessageInts reads the 3 or 4 ints after a section's messages; SLF 12 and 13 write 4.
func (d *decoder) postMessageInts(class string) ([]int64, error) {
	pos := d.offset()
	var ints []int64
	for len(ints) < maxPostMessageInts {
		isInt, err := d.peekIsInt()
		if err != nil {
			return nil, err
		}
		if !isInt {
			break
		}

		n, err := d.int(class + " status ints")
		if err != nil {
			return nil, err
		}
		ints = append(ints, n)
	}

	if len(ints) < 3 || len(ints) > 4 {
		return nil, fmt.Errorf("%w at %d: %s status ints: want 3 or 4, got %d", ErrLayout, pos, class, len(ints))
	}

	return ints, nil
}

// trailing reads the 0 or 1 int after a section's attachments; of the versions seen, only SLF 13 writes one.
func (d *decoder) trailing(class string) ([]int64, error) {
	var ints []int64
	for {
		isInt, err := d.peekIsInt()
		if err != nil || !isInt {
			return ints, err
		}
		if len(ints) == 1 {
			return nil, fmt.Errorf("%w at %d: %s: a second trailing int", ErrLayout, d.tokPos, class)
		}

		n, err := d.int(class + " trailing int")
		if err != nil {
			return nil, err
		}
		ints = append(ints, n)
	}
}

// sameShape rejects a section whose int counts differ from the first section's: real logs never mix them.
func (d *decoder) sameShape(s *Section) error {
	got := intShape{status: len(s.Ints), trailing: len(s.Trailing)}
	if !d.haveShape {
		d.shape, d.haveShape = got, true

		return nil
	}
	if got != d.shape {
		return fmt.Errorf("%w at %d: %s: %d status and %d trailing ints, the log's first section %d and %d",
			ErrLayout, d.offset(), s.Class, got.status, got.trailing, d.shape.status, d.shape.trailing)
	}

	return nil
}

func (d *decoder) unitTest() (*UnitTest, error) {
	var u UnitTest
	err := d.strs(unitTestSectionClass, field{"tests passed", &u.TestsPassed}, field{"duration", &u.Duration},
		field{"summary", &u.Summary}, field{"suite name", &u.SuiteName}, field{"test name", &u.TestName},
		field{"performance output", &u.PerformanceTestOutput})
	if err != nil {
		return nil, err
	}

	return &u, nil
}

func kindName(k Kind) string {
	switch k {
	case KindInt:
		return "int"
	case KindString:
		return "string"
	case KindDouble:
		return "double"
	case KindNil:
		return "nil"
	case KindClassName:
		return "class name"
	case KindClassRef:
		return "class"
	case KindListHeader:
		return "list"
	case KindJSONAttachment:
		return "JSON"
	default:
		return fmt.Sprintf("kind %d", k)
	}
}
