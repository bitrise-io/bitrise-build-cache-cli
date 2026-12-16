package slf

import "fmt"

// Message is an activity log message: a diagnostic, a note or an action, with its own SubMessages.
type Message struct {
	Class                 string
	Title                 string
	ShortTitle            string
	TimeEmitted           int64
	RangeEnd              int64
	RangeStart            int64
	SubMessages           []Message
	Severity              int64
	Type                  string
	Location              *DocumentLocation
	Category              string
	SecondaryLocations    []DocumentLocation
	AdditionalDescription string
	// Action is set on an IDEActivityLogActionMessage only.
	Action string
}

// DocumentLocation is where a message or section points; Timestamp is a CF absolute time.
type DocumentLocation struct {
	Class     string
	URL       string
	Timestamp float64
	// StartingLine to LocationEncoding are a DVTTextDocumentLocation's, zero-based as written; -1 is unset.
	StartingLine        int64
	StartingColumn      int64
	EndingLine          int64
	EndingColumn        int64
	CharacterRangeEnd   int64
	CharacterRangeStart int64
	LocationEncoding    int64
	// Member is a DVTMemberDocumentLocation's member, or an IBDocumentMemberLocation's identifier.
	Member string
}

// Attachment is a section attachment; JSON is empty when the payload is nil.
type Attachment struct {
	Class        string
	Identifier   string
	MajorVersion int64
	MinorVersion int64
	JSON         string
}

// Private — record decoding

const (
	actionMessageClass = "IDEActivityLogActionMessage"
	attachmentClass    = "IDEFoundation.IDEActivityLogSectionAttachment"
	ibMemberClass      = "IBMemberID"
)

func isMessageClass(class string) bool {
	switch class {
	case "IDEActivityLogMessage", "IDEDiagnosticActivityLogMessage", "IDEClangDiagnosticActivityLogMessage", actionMessageClass:
		return true
	default:
		return false
	}
}

func (d *decoder) message() (Message, error) {
	pos := d.offset()
	if err := d.enter(pos); err != nil {
		return Message{}, err
	}
	defer d.leave()

	class, err := d.class("message", false)
	if err != nil {
		return Message{}, err
	}
	if !isMessageClass(class) {
		return Message{}, fmt.Errorf("%w at %d: message: unknown class %q", ErrLayout, pos, class)
	}

	m := Message{Class: class}
	if err := d.messageHead(&m); err != nil {
		return Message{}, err
	}
	if err := d.messageTail(&m); err != nil {
		return Message{}, err
	}

	return m, nil
}

func (d *decoder) messageHead(m *Message) error {
	err := d.strs(m.Class, field{"title", &m.Title}, field{"short title", &m.ShortTitle})
	if err != nil {
		return err
	}

	for _, f := range []struct {
		name string
		dst  *int64
	}{{"time emitted", &m.TimeEmitted}, {"range end", &m.RangeEnd}, {"range start", &m.RangeStart}} {
		if *f.dst, err = d.int(m.Class + " " + f.name); err != nil {
			return err
		}
	}

	m.SubMessages, err = listOf(d, m.Class+" sub-messages", d.message)

	return err
}

func (d *decoder) messageTail(m *Message) error {
	var err error
	if m.Severity, err = d.int(m.Class + " severity"); err != nil {
		return err
	}
	if m.Type, err = d.str(m.Class + " type"); err != nil {
		return err
	}
	if m.Location, err = d.location(m.Class + " location"); err != nil {
		return err
	}
	if m.Category, err = d.str(m.Class + " category"); err != nil {
		return err
	}
	if m.SecondaryLocations, err = listOf(d, m.Class+" secondary locations", d.requiredLocation); err != nil {
		return err
	}
	if m.AdditionalDescription, err = d.str(m.Class + " additional description"); err != nil {
		return err
	}
	if m.Class == actionMessageClass {
		m.Action, err = d.str(m.Class + " action")
	}

	return err
}

func (d *decoder) location(what string) (*DocumentLocation, error) {
	pos := d.offset()
	class, err := d.class(what, true)
	if err != nil || class == "" {
		return nil, err
	}

	loc, err := d.locationFields(pos, class)
	if err != nil {
		return nil, err
	}

	return &loc, nil
}

func (d *decoder) requiredLocation() (DocumentLocation, error) {
	pos := d.offset()
	class, err := d.class("location", false)
	if err != nil {
		return DocumentLocation{}, err
	}

	return d.locationFields(pos, class)
}

func (d *decoder) locationFields(pos int, class string) (DocumentLocation, error) {
	loc := DocumentLocation{Class: class}

	var err error
	if loc.URL, err = d.str(class + " url"); err != nil {
		return loc, err
	}
	if loc.Timestamp, err = d.double(class + " timestamp"); err != nil {
		return loc, err
	}

	switch class {
	case "DVTDocumentLocation", "Xcode3ProjectDocumentLocation", "IDELogDocumentLocation":
		return loc, nil
	case "DVTTextDocumentLocation":
		return loc, d.textLocation(&loc)
	case "DVTMemberDocumentLocation":
		loc.Member, err = d.str(class + " member")

		return loc, err
	case "IBDocumentMemberLocation":
		return loc, d.ibMemberLocation(&loc)
	default:
		return loc, fmt.Errorf("%w at %d: location: unknown class %q", ErrLayout, pos, class)
	}
}

func (d *decoder) textLocation(loc *DocumentLocation) error {
	for _, dst := range []*int64{
		&loc.StartingLine, &loc.StartingColumn, &loc.EndingLine, &loc.EndingColumn,
		&loc.CharacterRangeEnd, &loc.CharacterRangeStart, &loc.LocationEncoding,
	} {
		n, err := d.int(loc.Class + " position")
		if err != nil {
			return err
		}
		*dst = n
	}

	return nil
}

// ibMemberLocation reads the member's class and identifier, then the nil attribute search location.
func (d *decoder) ibMemberLocation(loc *DocumentLocation) error {
	pos := d.offset()
	class, err := d.class(loc.Class+" member", false)
	if err != nil {
		return err
	}
	if class != ibMemberClass {
		return fmt.Errorf("%w at %d: %s member: unknown class %q", ErrLayout, pos, loc.Class, class)
	}

	if loc.Member, err = d.str(loc.Class + " member identifier"); err != nil {
		return err
	}

	tok, pos, err := d.next(loc.Class + " attribute search location")
	if err != nil {
		return err
	}
	if tok.Kind != KindNil {
		return wantErr(pos, loc.Class+" attribute search location", "nil", tok)
	}

	return nil
}

func (d *decoder) attachment() (Attachment, error) {
	var (
		a   Attachment
		err error
	)
	pos := d.offset()
	if a.Class, err = d.class("attachment", false); err != nil {
		return a, err
	}
	if a.Class != attachmentClass {
		return a, fmt.Errorf("%w at %d: attachment: unknown class %q", ErrLayout, pos, a.Class)
	}
	if a.Identifier, err = d.str(a.Class + " identifier"); err != nil {
		return a, err
	}
	if a.MajorVersion, err = d.int(a.Class + " major version"); err != nil {
		return a, err
	}
	if a.MinorVersion, err = d.int(a.Class + " minor version"); err != nil {
		return a, err
	}
	a.JSON, err = d.payload(a.Class + " payload")

	return a, err
}
