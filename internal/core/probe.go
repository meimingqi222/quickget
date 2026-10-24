package core

import (
	"errors"
	"strings"
)

// Probe 是探测远端的结果：体积、是否支持 Range、文件名、是否其实是 m3u8。
type Probe struct {
	URL         string
	Protocol    Protocol
	Size        uint64
	Ranges      bool
	Filename    string
	ContentType string
	ETag        string
}

var ErrUnknownProtocol = errors.New("unknown protocol")

func ProbeURL(url, ua string) (Probe, error) {
	protocol := DetectProtocol(url)
	switch protocol {
	case ProtocolMagnet:
		return Probe{
			URL:         url,
			Protocol:    ProtocolMagnet,
			Ranges:      true,
			Filename:    FilenameFromSource(url),
			ContentType: "application/x-bittorrent",
		}, nil
	case ProtocolUnknown:
		return Probe{}, ErrUnknownProtocol
	case ProtocolFTP:
		return probeFTP(url)
	}
	client, err := NewHTTPClient(ua, "")
	if err != nil {
		return Probe{}, err
	}
	info, err := ProbeRemote(client, url, "", "")
	if err != nil {
		return Probe{}, err
	}
	if strings.Contains(info.ContentType, "mpegurl") || strings.Contains(info.ContentType, "m3u8") || strings.Contains(info.FinalURL, ".m3u8") {
		protocol = ProtocolHLS
	}
	filename := info.Filename
	if filename == "" {
		filename = FilenameFromURL(info.FinalURL)
	}
	return Probe{
		URL:         info.FinalURL,
		Protocol:    protocol,
		Size:        info.Size,
		Ranges:      info.Ranges,
		Filename:    filename,
		ContentType: info.ContentType,
		ETag:        info.ETag,
	}, nil
}
