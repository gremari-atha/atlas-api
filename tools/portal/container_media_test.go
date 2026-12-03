package portal_test

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"testing"
)

func uploadContainerMedia(t *testing.T, origin, token string) (string, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "synthetic-container-logo.png")
	if err != nil {
		t.Fatal(err)
	}
	picture := image.NewNRGBA(image.Rect(0, 0, 20, 20))
	for y := 0; y < 20; y++ {
		for x := 0; x < 20; x++ {
			picture.Set(x, y, color.NRGBA{R: 30, G: 160, B: 190, A: 255})
		}
	}
	if err := png.Encode(part, picture); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	request, err := http.NewRequest("POST", origin+"/media", &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "VC "+token)
	request.Header.Set("x-tenant-id", "portal_http")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != 201 {
		t.Fatalf("actual API Media upload status%d", response.StatusCode)
	}
	var envelope struct {
		Data struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		}
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Data.ID == "" || envelope.Data.URL == "" {
		t.Fatal("actual Media upload projection missing")
	}
	return envelope.Data.ID, envelope.Data.URL
}
