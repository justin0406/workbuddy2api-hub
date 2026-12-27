package server

import (
	"bufio"
	"io"
	"strings"
	"sync"
)

// sseBufPool 复用服务端流式读取的 16KB bufio.Reader（WB-04 第 4 步缓冲池化：只池化
// bufio/字节缓冲）。归还前 Reset 成空 reader，不保留对上游客体的引用。
var sseBufPool = sync.Pool{New: func() any {
	return bufio.NewReaderSize(strings.NewReader(""), sseReadBufSize)
}}

func newSSEBufReader(r io.Reader) *bufio.Reader {
	br := sseBufPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func putSSEBufReader(br *bufio.Reader) {
	if br == nil {
		return
	}
	br.Reset(strings.NewReader(""))
	sseBufPool.Put(br)
}
