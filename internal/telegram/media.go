package telegram

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"strconv"
)

func (c *Client) SendPhoto(ctx context.Context, chat int64, caption string, png []byte) error {
	return c.upload(ctx, chat, "sendPhoto", "photo", "prices.png", caption, png)
}

func (c *Client) SendCSV(ctx context.Context, chat int64, caption string, csv []byte) error {
	return c.upload(ctx, chat, "sendDocument", "document", "prices.csv", caption, csv)
}

func (c *Client) upload(ctx context.Context, chat int64, method, field, filename, caption string, data []byte) error {
	if chat == 0 {
		return errors.New("telegram chat ID is required")
	}
	if len(data) == 0 || len(data) > 2<<20 {
		return errors.New("attachment must be 1 byte to 2 MiB")
	}
	caption = FitHTML(caption, 1024, "…")
	err := c.uploadOnce(ctx, chat, method, field, filename, caption, "HTML", data)
	if errors.Is(err, errParseEntities) {
		err = c.uploadOnce(ctx, chat, method, field, filename, StripHTML(caption), "", data)
	}
	return err
}

func (c *Client) uploadOnce(ctx context.Context, chat int64, method, field, filename, caption, parseMode string, data []byte) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("chat_id", strconv.FormatInt(chat, 10)); err != nil {
		return err
	}
	if err := writer.WriteField("caption", caption); err != nil {
		return err
	}
	if parseMode != "" {
		if err := writer.WriteField("parse_mode", parseMode); err != nil {
			return err
		}
	}
	part, err := writer.CreateFormFile(field, filename)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+c.token+"/"+method, &body)
	if err != nil {
		return errors.New("cannot construct Telegram media request")
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	var message Message
	if err := c.request(ctx, method, req, &message); err != nil {
		return err
	}
	if message.ID <= 0 {
		return c.protocolError()
	}
	return nil
}
