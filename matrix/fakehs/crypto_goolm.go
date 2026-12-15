// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build goolm

package main

import (
	"context"
	"log"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// startCrypto makes cli an encrypting client (goolm, keys in memory) and
// runs its /sync loop, recording what owners send once it is decrypted.
func (s *server) startCrypto(cli *mautrix.Client) error {
	cli.StateStore = mautrix.NewMemoryStateStore()
	syncer := cli.Syncer.(*mautrix.DefaultSyncer)
	syncer.OnEvent(cli.StateStoreSyncHandler)
	helper, err := cryptohelper.NewCryptoHelper(cli, []byte("remote pickle key"), crypto.NewMemoryStore(nil))
	if err != nil {
		return err
	}
	if err := helper.Init(s.ctx); err != nil {
		return err
	}
	cli.Crypto = helper
	syncer.OnEventType(event.EventMessage, func(ctx context.Context, evt *event.Event) {
		if evt.Mautrix.EventSource&event.SourceDecrypted == 0 {
			return
		}
		s.mu.Lock()
		skip := s.isRemo[evt.Sender.String()] || s.seen[evt.ID.String()]
		s.seen[evt.ID.String()] = true
		s.mu.Unlock()
		if skip {
			return
		}
		c := evt.Content.AsMessage()
		it := item{Room: evt.RoomID.String(), Sender: evt.Sender.String(), Body: c.Body, At: time.Now().UnixNano(), Type: string(c.MsgType)}
		if c.Info != nil {
			it.Size = c.Info.Size
		}
		s.record(it)
	})
	// A plain /sync loop: the fake has no filter endpoint, which
	// Client.Sync would need.
	go func() {
		since := ""
		for s.ctx.Err() == nil {
			resp, err := cli.SyncRequest(s.ctx, 2000, since, "", false, "")
			if err == nil {
				err = syncer.ProcessResponse(s.ctx, resp, since)
			}
			if err != nil {
				log.Printf("%s sync: %v", cli.UserID, err)
				time.Sleep(time.Second)
				continue
			}
			since = resp.NextBatch
		}
	}()
	return nil
}

// fileContent uploads an image of n bytes (an encrypted attachment in an
// encrypted room) and returns the message for it, captioned text.
func (s *server) fileContent(rm *remote, enc bool, text string, n int) (*event.MessageEventContent, error) {
	data := png(n)
	c := &event.MessageEventContent{MsgType: event.MsgImage, Body: text, FileName: "photo.png",
		Info: &event.FileInfo{MimeType: "image/png", Size: n}}
	if !enc {
		up, err := rm.cli.UploadMedia(s.ctx, mautrix.ReqUploadMedia{ContentBytes: data, ContentType: "image/png"})
		if err != nil {
			return nil, err
		}
		c.URL = up.ContentURI.CUString()
		return c, nil
	}
	ef := attachment.NewEncryptedFile()
	ef.EncryptInPlace(data)
	up, err := rm.cli.UploadMedia(s.ctx, mautrix.ReqUploadMedia{ContentBytes: data, ContentType: "application/octet-stream"})
	if err != nil {
		return nil, err
	}
	c.File = &event.EncryptedFileInfo{EncryptedFile: *ef, URL: id.ContentURIString(up.ContentURI.CUString())}
	return c, nil
}
