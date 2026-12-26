package connector

import (
	"bytes"
	"context"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"path"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

// convertMessage makes the Matrix message of a Cantibeam one. A shared file is fetched from the portal,
// decrypted, and put on the Matrix server; its text, if any, becomes its caption.
func (c *Client) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, item *incoming) (*bridgev2.ConvertedMessage, error) {
	part := &bridgev2.ConvertedMessagePart{
		Type:       event.EventMessage,
		DBMetadata: &MessageMetadata{Seq: item.message.Seq},
	}
	switch {
	case item.content == nil:
		part.Content = &event.MessageEventContent{MsgType: event.MsgNotice, Body: item.notice}
	case item.content.File == nil:
		part.Content = &event.MessageEventContent{MsgType: event.MsgText, Body: item.content.Text}
	default:
		part.Content = c.convertFile(ctx, portal, intent, item.content)
	}
	return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}}, nil
}

func (c *Client) convertFile(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, content *cantibeam.Content) *event.MessageEventContent {
	file := content.File
	name := fileName(file.Name)
	failed := func(why string) *event.MessageEventContent {
		body := "The file " + name + " " + why
		if content.Text != "" {
			body = content.Text + "\n\n" + body
		}
		return &event.MessageEventContent{MsgType: event.MsgNotice, Body: body}
	}
	limit := c.maxFileBytes()
	if file.Size > limit {
		return failed("is too large for the bridge.")
	}
	data, err := c.session.File(ctx, file, limit)
	switch {
	case cantibeam.Is(err, cantibeam.Refused):
		return failed("is no longer on the portal.")
	case err != nil:
		zerolog.Ctx(ctx).Err(err).Str("file_id", file.ID).Msg("A shared file could not be read")
		return failed("could not be read.")
	}
	mimeType := file.Type
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	uri, encrypted, err := intent.UploadMedia(ctx, portal.MXID, data, name, mimeType)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("file_id", file.ID).Msg("A shared file could not be put on the Matrix server")
		return failed("could not be put on the Matrix server.")
	}
	out := &event.MessageEventContent{
		MsgType:  messageType(mimeType),
		Body:     name,
		FileName: name,
		URL:      uri,
		File:     encrypted,
		Info:     &event.FileInfo{MimeType: mimeType, Size: len(data)},
	}
	if content.Text != "" {
		out.Body = content.Text // A body that differs from the file name is the caption.
	}
	if out.MsgType == event.MsgImage {
		if config, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			out.Info.Width, out.Info.Height = config.Width, config.Height
		}
	}
	return out
}

func messageType(mimeType string) event.MessageType {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return event.MsgImage
	case strings.HasPrefix(mimeType, "video/"):
		return event.MsgVideo
	case strings.HasPrefix(mimeType, "audio/"):
		return event.MsgAudio
	default:
		return event.MsgFile
	}
}

// fileName gives a shared file's name without anything that looks like a folder.
func fileName(name string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), `\`, "/"))
	if name == "" || name == "." || name == "/" {
		return "file"
	}
	return name
}
