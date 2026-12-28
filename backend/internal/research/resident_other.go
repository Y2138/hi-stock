//go:build !darwin || !cgo

package research

func workerRSS(int) uint64 { return 0 }
