package tile

func FrozenHas(id string) bool {
	frozen.Lock()
	defer frozen.Unlock()
	_, ok := frozen.m[id]
	return ok
}
