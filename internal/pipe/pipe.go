// Package pipe joins two connections.
package pipe

import "io"

// Both copies each side into the other until either ends, then closes both.
func Both(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	copyTo := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go copyTo(a, b)
	go copyTo(b, a)
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}
