package cdnpurge

type Purger struct{}

func (*Purger) Enqueue(path string) {}
