package protocol

// Include exposes an existing operation in another table for the same service.
func (t *Table) Include(from *Table, name string) {
	op, ok := from.Op(name)
	if !ok || from.Service != t.Service {
		panic(t.Service + ": cannot include operation " + name)
	}
	if _, duplicate := t.ops[name]; duplicate {
		panic(t.Service + ": operation registered twice: " + name)
	}
	t.ops[name] = op
}
