package pan

type Account struct {
	ID     string
	Name   string
	Avatar string
	Level  string
	Space  AccountSpace
}

type AccountSpace struct {
	Total     SpaceAmount
	Used      SpaceAmount
	Remaining SpaceAmount
}

type SpaceAmount struct {
	Bytes     int64
	Formatted string
}
