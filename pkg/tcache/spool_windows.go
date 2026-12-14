package tcache

// freeBytes is not known on Windows, so saves go straight to storage there.
func freeBytes(string) int64 { return 0 }
