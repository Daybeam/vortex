package samename

// TypeA has a Close method — same name as TypeB.Close but different receiver.
type TypeA struct{}

func (TypeA) Close() string { return "A" }

// CallA calls TypeA.Close — should be the only caller of TypeA.Close.
func CallA() string {
	a := TypeA{}
	return a.Close()
}
