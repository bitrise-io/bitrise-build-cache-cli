package wrapperless

import "time"

type PrimaryAction string

const (
	PrimaryActionBuild   PrimaryAction = "build"
	PrimaryActionArchive PrimaryAction = "archive"
	PrimaryActionTest    PrimaryAction = "test"
	PrimaryActionAnalyze PrimaryAction = "analyze"
)

type Start struct {
	At              time.Time
	DerivedDataPath string
	BuildRequestHex string
	Action          PrimaryAction
	Scheme          string
}

type End struct {
	At               time.Time
	Scheme           string
	Project          string
	Workspace        string
	Configuration    string
	Action           PrimaryAction
	Success          bool
	UniqueIdentifier string
	Duration         time.Duration
	// XCActivityLogPath is the sealed sibling log at
	// <ddRoot>/Logs/Build/<uniqueIdentifier>.xcactivitylog. Enriched-emit path
	// reads CompilationCacheMetrics from here; empty when the manifest
	// predates that layout.
	XCActivityLogPath string
}

type Quit struct {
	At          time.Time
	PID         int
	StartTimeMS int64
	AncestryIDE bool
}

type Peer struct {
	ParentInvocationID string
}

type Flush struct {
	ParentInvocationID string
	done               chan struct{}
}

// EventKind tags which signal struct a TimelineEvent carries so Allocator's
// single-reader goroutine can dispatch without a type switch across the
// public signal types.
type EventKind int

const (
	EventKindStart EventKind = iota
	EventKindEnd
	EventKindQuit
	EventKindPeer
	EventKindFlush
)

type TimelineEvent struct {
	Kind  EventKind
	Start Start
	End   End
	Quit  Quit
	Peer  Peer
	Flush Flush
}
