package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func postForm(t *testing.T, h http.Handler, field string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile(field, "label.png")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(data)
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/convert", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestConvertUpload(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()
	h := newHandler(conv)

	s := newSheet(t, 8.5, 11)
	s.label(2, 2, true)
	var label, blank bytes.Buffer
	if err := png.Encode(&label, s.Gray); err != nil {
		t.Fatal(err)
	}
	white := image.NewGray(image.Rect(0, 0, 200, 200))
	draw.Draw(white, white.Rect, image.NewUniform(color.White), image.Point{}, draw.Src)
	if err := png.Encode(&blank, white); err != nil {
		t.Fatal(err)
	}

	if rec := postForm(t, h, "label", label.Bytes()); rec.Code != http.StatusOK ||
		!bytes.HasPrefix(rec.Body.Bytes(), []byte("%PDF-")) || rec.Header().Get("X-Label-Pages") != "1" {
		t.Errorf("label upload: status %d, pages %q", rec.Code, rec.Header().Get("X-Label-Pages"))
	}
	if rec := postForm(t, h, "label", blank.Bytes()); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("blank upload: status %d, want 422", rec.Code)
	}
	if rec := postForm(t, h, "other", label.Bytes()); rec.Code != http.StatusBadRequest {
		t.Errorf("wrong field: status %d, want 400", rec.Code)
	}
	if rec := postForm(t, h, "label", make([]byte, maxUpload+1)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized upload: status %d, want 413", rec.Code)
	}
}
