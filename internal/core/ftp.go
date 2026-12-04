package core

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/jlaffaye/ftp"
)

// FTP 单连接下载，支持 REST 续传。

type FTPTarget struct {
	Host, User, Pass, Path string
	Port                   uint16
}

func ParseFTP(raw string) (FTPTarget, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return FTPTarget{}, err
	}
	if u.Hostname() == "" {
		return FTPTarget{}, errors.New("FTP 地址里没有主机")
	}
	t := FTPTarget{Host: u.Hostname(), Port: 21, User: "anonymous", Pass: "quickget@localhost", Path: u.Path}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil {
			return FTPTarget{}, err
		}
		t.Port = uint16(n)
	}
	if u.User != nil {
		if name := u.User.Username(); name != "" {
			t.User = name
		}
		if pass, ok := u.User.Password(); ok {
			t.Pass = pass
		}
	}
	if t.Path == "" {
		t.Path = "/"
	}
	return t, nil
}

func probeFTP(raw string) (Probe, error) {
	t, err := ParseFTP(raw)
	if err != nil {
		return Probe{}, err
	}
	c, err := connectFTP(context.Background(), t)
	if err != nil {
		return Probe{}, err
	}
	size, _ := c.FileSize(t.Path)
	_ = c.Quit()
	return Probe{
		URL:      raw,
		Protocol: ProtocolFTP,
		Size:     uint64(max(size, 0)),
		Ranges:   size > 0,
		Filename: FilenameFromURL(raw),
	}, nil
}

func connectFTP(ctx context.Context, t FTPTarget) (*ftp.ServerConn, error) {
	addr := net.JoinHostPort(t.Host, strconv.Itoa(int(t.Port)))
	c, err := ftp.Dial(addr, ftp.DialWithContext(ctx), ftp.DialWithTimeout(15*time.Second))
	if err != nil {
		return nil, err
	}
	if err := c.Login(t.User, t.Pass); err != nil {
		_ = c.Quit()
		return nil, err
	}
	if err := c.Type(ftp.TransferTypeBinary); err != nil {
		_ = c.Quit()
		return nil, err
	}
	return c, nil
}

type FTPJob struct {
	URL      string
	Dest     string
	Part     string
	Progress *LiveProgress
	Ctrl     *Control
	Limiter  *DownloadLimiter
}

func DownloadFTP(job FTPJob) JobOutcome {
	permit := AcquireNetworkWorker(job.Ctrl)
	if permit == nil {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.Progress.Total())
	}
	defer permit.Release()
	t, err := ParseFTP(job.URL)
	if err != nil {
		return Failed(err.Error())
	}
	c, err := connectFTP(job.Ctrl.Context(), t)
	if err != nil {
		if job.Ctrl.Interrupted() {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.Progress.Total())
		}
		return Failed(err.Error())
	}
	defer c.Quit()
	// 暂停 / 取消时直接断开控制连接，正在阻塞的读取随之返回。
	stopWatch := context.AfterFunc(job.Ctrl.Context(), func() { _ = c.Quit() })
	defer stopWatch()

	fileSize, _ := c.FileSize(t.Path)
	size := uint64(max(fileSize, 0))
	job.Progress.SetTotal(size)

	var resumeFrom uint64
	if st, err := os.Stat(job.Part); err == nil {
		resumeFrom = uint64(st.Size())
	}
	if resumeFrom > 0 {
		job.Progress.Reset(resumeFrom)
	}
	resp, err := c.RetrFrom(t.Path, resumeFrom)
	if err != nil && resumeFrom > 0 && !job.Ctrl.Interrupted() {
		// 服务器不认 REST：丢掉旧的 .part 从头来。
		_ = os.Remove(job.Part)
		job.Progress.Reset(0)
		resp, err = c.RetrFrom(t.Path, 0)
	}
	if err != nil {
		if job.Ctrl.Interrupted() {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), size)
		}
		return Failed(err.Error())
	}

	if err := CheckSpaceForPart(job.Part, size); err != nil {
		resp.Close()
		return Failed(err.Error())
	}
	f, err := OpenPart(job.Part)
	if err != nil {
		resp.Close()
		return Failed(err.Error())
	}
	if size > 0 {
		Preallocate(f, size)
	}
	offset := job.Progress.Downloaded()
	buf := make([]byte, 256*1024)
	var transferErr error
	for !job.Ctrl.Interrupted() {
		allowed := job.Limiter.Acquire(len(buf), job.Ctrl)
		if allowed == 0 {
			break
		}
		n, rerr := resp.Read(buf[:allowed])
		if n > 0 {
			if _, err := f.WriteAt(buf[:n], int64(offset)); err != nil {
				transferErr = err
				break
			}
			offset += uint64(n)
			job.Progress.Add(uint64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			transferErr = rerr
			break
		}
	}
	closeErr := resp.Close()
	f.Close()

	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), size)
	}
	if transferErr == nil {
		transferErr = closeErr
	}
	if transferErr != nil {
		return Failed(transferErr.Error())
	}
	if err := FinalizePart(job.Part, job.Dest); err != nil {
		return Failed(err.Error())
	}
	finalSize := max(job.Progress.Downloaded(), size)
	job.Progress.SetTotal(finalSize)
	return Completed(finalSize, job.Dest)
}
