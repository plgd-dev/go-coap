package closeonce

// Calls returns how many calls of Close c has seen.
func Calls(c *Closer) int32 { return c.calls.Load() }
