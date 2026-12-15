// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !goolm

package main

import (
	"errors"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
)

var errNoCrypto = errors.New("encrypted rooms need a -tags goolm build")

func (s *server) startCrypto(cli *mautrix.Client) error { return errNoCrypto }

func (s *server) fileContent(rm *remote, enc bool, text string, n int) (*event.MessageEventContent, error) {
	if enc {
		return nil, errNoCrypto
	}
	up, err := rm.cli.UploadMedia(s.ctx, mautrix.ReqUploadMedia{ContentBytes: png(n), ContentType: "image/png"})
	if err != nil {
		return nil, err
	}
	return &event.MessageEventContent{MsgType: event.MsgImage, Body: text, FileName: "photo.png",
		Info: &event.FileInfo{MimeType: "image/png", Size: n}, URL: up.ContentURI.CUString()}, nil
}
