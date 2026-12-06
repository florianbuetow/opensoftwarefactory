package test

type conditionKind byte

const (
	// ok: go.no-constant-assignments
	conditionNone conditionKind = iota
	conditionCreate
	conditionMatch
)

type visitState uint8

const (
	// ok: go.no-constant-assignments
	visitUnseen visitState = iota
	visitActive
	visitDone
)

const (
	// ruleid: go.no-constant-assignments
	untypedUnknown = iota
	untypedActive
)

func assignments() {
	// ruleid: go.no-constant-assignments
	ordinary := 2
}

// ok: go.no-constant-assignments
const maxDecimalExponent = 1_000_000

// ruleid: go.no-constant-assignments
const requestLimit = 1_000_000

func changedBound() {
	// ruleid: go.no-constant-assignments
	const maxDecimalExponent = 2_000_000
}

func bareTimeUnit() {
	// ruleid: go.no-constant-assignments
	timeout := time.Minute
	_ = timeout
}
