package samename

// TypeB has a Close method — same name as TypeA.Close but different receiver.
type TypeB struct{}

func (TypeB) Close() string { return "B" }

// CallB calls TypeB.Close — should be the only caller of TypeB.Close.
func CallB() string {
	b := TypeB{}
	return b.Close()
}
