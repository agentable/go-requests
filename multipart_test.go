package requests

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/test-go/testify/require"
)

func TestMultipartBuilder(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseMultipartForm(10 << 20)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		fileHeader := r.MultipartForm.File["avatar"][0]
		assert.Equal(t, "avatar.txt", fileHeader.Filename)
		assert.Equal(t, "text/plain", fileHeader.Header.Get("Content-Type"))
		if diff := cmp.Diff([]string{"alice"}, r.MultipartForm.Value["user"]); diff != "" {
			t.Errorf("multipart form field mismatch (-want +got):\n%s", diff)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	body := NewMultipart().
		Field("user", "alice").
		Part(FilePart{
			Field:       "avatar",
			Filename:    "avatar.txt",
			ContentType: "text/plain",
			Body:        strings.NewReader("hello"),
		})

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Post("/").Multipart(body).Send(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
}

func TestMultipartFieldWithContentType(t *testing.T) {
	type wirePart struct {
		name, filename, contentType, body string
		hasFilename                       bool
	}
	const fieldName = `元"数据`
	const fieldDisposition = `form-data; name="元\"数据"`
	const mediaType = "application/json; charset=utf-8"
	const jsonValue = `{"reviewed":true}`
	const fileBody = "hello"
	want := []wirePart{
		{name: fieldName, contentType: mediaType, body: jsonValue},
		{name: fieldName, body: "plain"},
		{name: fieldName, contentType: "text/plain"},
		{name: fieldName, body: "default media"},
		{name: "upload", filename: "hello.txt", contentType: "text/plain", body: fileBody, hasFilename: true},
	}
	tests := []struct {
		name       string
		replayable bool
		wantSends  int32
	}{
		{name: "streaming", wantSends: 1},
		{name: "replayable", replayable: true, wantSends: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				reader, err := r.MultipartReader()
				if !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var got []wirePart
				for {
					part, err := reader.NextRawPart()
					if errors.Is(err, io.EOF) {
						break
					}
					if !assert.NoError(t, err) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					contentDisposition := part.Header.Get("Content-Disposition")
					disposition, params, err := mime.ParseMediaType(contentDisposition)
					if !assert.NoError(t, err) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					assert.Equal(t, "form-data", disposition)
					body, err := io.ReadAll(part)
					if !assert.NoError(t, err) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					filename, hasFilename := params["filename"]
					if !hasFilename {
						assert.Equal(t, fieldDisposition, contentDisposition)
					}
					got = append(got, wirePart{
						name: params["name"], filename: filename, hasFilename: hasFilename,
						contentType: part.Header.Get("Content-Type"), body: string(body),
					})
				}
				assert.Equal(t, want, got)
				if test.replayable && r.URL.Path == "/start" {
					http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)

			source := newTrackingReadCloser(fileBody)
			multipart := NewMultipart().
				FieldWithContentType(fieldName, jsonValue, mediaType).
				Field(fieldName, "plain").
				FieldWithContentType(fieldName, "", "text/plain").
				FieldWithContentType(fieldName, "default media", "").
				Part(FilePart{Field: "upload", Filename: "hello.txt", ContentType: "text/plain", Body: source})
			if test.replayable {
				multipart.Replayable(4096)
			}
			request := newTestClient(t, WithBaseURL(server.URL)).Post("/start").Multipart(multipart)
			preview, err := request.Preview(t.Context())
			require.NoError(t, err)
			previewFields := preview.Body().Multipart().Fields()
			require.Len(t, previewFields, 1)
			assert.Equal(t, fieldName, previewFields[0].Name())
			require.Len(t, previewFields[0].Values(), 4)
			for _, value := range previewFields[0].Values() {
				assert.Equal(t, PreviewValueOmitted, value.State())
			}
			require.Len(t, preview.Body().Multipart().Files(), 1)

			prepared, err := request.Prepare(t.Context(), PrepareOptions{})
			require.NoError(t, err)
			preparedFields := prepared.Body().Multipart().Fields()
			require.Len(t, preparedFields, 1)
			assert.Equal(t, fieldName, preparedFields[0].Name())
			require.Len(t, preparedFields[0].Values(), 4)
			for _, value := range preparedFields[0].Values() {
				assert.Equal(t, PreparedValueRedacted, value.State())
			}
			require.Len(t, prepared.Body().Multipart().Files(), 1)
			assert.Zero(t, sends.Load())
			assert.Zero(t, source.readBytes.Load())
			assert.False(t, source.closed.Load())

			resp, err := request.Send(t.Context())
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode())
			assert.Equal(t, test.wantSends, sends.Load())
			assert.Equal(t, int64(len(fileBody)), source.readBytes.Load())
			assert.False(t, source.closed.Load())
		})
	}

	for _, test := range []struct {
		name        string
		fieldName   string
		contentType string
	}{
		{name: "invalid media type with line breaks", contentType: "application/json\r\n"},
		{name: "invalid media type without subtype", contentType: "json"},
		{name: "invalid media type with NUL", contentType: "application/json; example=\"a\x00b\""},
		{name: "invalid media type with DEL", contentType: "application/json; example=\"a\x7fb\""},
		{name: "invalid field name with control character", fieldName: "meta\x00data", contentType: mediaType},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)

			source := newTrackingReadCloser(fileBody)
			name := test.fieldName
			if name == "" {
				name = "metadata"
			}
			form := NewMultipart().
				FieldWithContentType(name, jsonValue, test.contentType).
				File("upload", "hello.txt", source)
			request := newTestClient(t, WithBaseURL(server.URL)).Post("/").Multipart(form)
			_, err := request.Preview(t.Context())
			assert.ErrorIs(t, err, ErrInvalidConfigValue)
			_, err = request.Prepare(t.Context(), PrepareOptions{})
			assert.ErrorIs(t, err, ErrInvalidConfigValue)
			_, err = request.Send(t.Context())
			assert.ErrorIs(t, err, ErrInvalidConfigValue)
			assert.Zero(t, sends.Load())
			assert.Zero(t, source.readBytes.Load())
			assert.False(t, source.closed.Load())
		})
	}
}

func TestQueryEncodedMultipartRequest(t *testing.T) {
	const rawQuery = "tag=visible&tag=a%2Cb,c"
	const fieldBody = `{"name":"sample"}`
	const fileBody = "borrowed file"
	var sends atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		assert.Equal(t, rawQuery, r.URL.RawQuery)
		assert.Equal(t, http.MethodPost, r.Method)
		reader, err := r.MultipartReader()
		if !assert.NoError(t, err) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, want := range []struct {
			name, mediaType, filename, value string
		}{
			{name: "metadata", mediaType: "application/json", value: fieldBody},
			{name: "upload", mediaType: "text/plain", filename: "payload.txt", value: fileBody},
		} {
			part, err := reader.NextRawPart()
			if !assert.NoError(t, err) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			disposition, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
			assert.NoError(t, err)
			assert.Equal(t, "form-data", disposition)
			assert.Equal(t, want.name, params["name"])
			filename, hasFilename := params["filename"]
			assert.Equal(t, want.filename != "", hasFilename)
			assert.Equal(t, want.filename, filename)
			assert.Equal(t, want.mediaType, part.Header.Get("Content-Type"))
			data, err := io.ReadAll(part)
			assert.NoError(t, err)
			assert.Equal(t, want.value, string(data))
		}
		_, err = reader.NextRawPart()
		assert.ErrorIs(t, err, io.EOF)
		if r.URL.Path == "/replay" {
			http.Redirect(w, r, "/finish?"+rawQuery, http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	client := newTestClient(t, WithBaseURL(server.URL))
	newRequest := func(path, encodedValue, mediaType string, replayable bool) (*RequestBuilder, *trackingReadCloser) {
		source := newTrackingReadCloser(fileBody)
		body := NewMultipart().FieldWithContentType("metadata", fieldBody, mediaType).
			Part(FilePart{Field: "upload", Filename: "payload.txt", ContentType: "text/plain", Body: source})
		if replayable {
			body.Replayable(4096)
		}
		return client.Post(path).QueryValue("tag", Public("visible")).QueryEncoded("tag", encodedValue).Multipart(body), source
	}

	for _, test := range []struct {
		name, path string
		replayable bool
		wantSends  int32
	}{
		{name: "streaming", path: "/stream", wantSends: 1},
		{name: "replayable", path: "/replay", replayable: true, wantSends: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, source := newRequest(test.path, "a%2Cb,c", "application/json", test.replayable)
			before := sends.Load()
			preview, err := request.Preview(t.Context())
			require.NoError(t, err)
			assert.Empty(t, preview.URL().RawQuery)
			previewQuery := preview.Query()
			require.Len(t, previewQuery, 1)
			assert.Equal(t, "tag", previewQuery[0].Key())
			require.Len(t, previewQuery[0].Values(), 2)
			for _, value := range previewQuery[0].Values() {
				assert.Equal(t, PreviewValueOmitted, value.State())
			}
			previewFields := preview.Body().Multipart().Fields()
			require.Len(t, previewFields, 1)
			assert.Equal(t, "metadata", previewFields[0].Name())
			require.Len(t, previewFields[0].Values(), 1)
			assert.Equal(t, PreviewValueOmitted, previewFields[0].Values()[0].State())

			prepared, err := request.Prepare(t.Context(), PrepareOptions{})
			require.NoError(t, err)
			preparedQuery := prepared.Query()
			require.Len(t, preparedQuery, 1)
			entries := preparedQuery[0].Values()
			require.Len(t, entries, 2)
			assert.Equal(t, "visible", entries[0].Value())
			assert.Equal(t, PreparedValueRedacted, entries[1].State())
			preparedFields := prepared.Body().Multipart().Fields()
			require.Len(t, preparedFields, 1)
			require.Len(t, preparedFields[0].Values(), 1)
			assert.Equal(t, PreparedValueRedacted, preparedFields[0].Values()[0].State())
			assert.Equal(t, before, sends.Load())
			assert.Zero(t, source.readBytes.Load())
			assert.False(t, source.closed.Load())

			if test.replayable {
				response, err := request.Send(t.Context())
				require.NoError(t, err)
				assert.Equal(t, http.StatusNoContent, response.StatusCode())
			} else {
				response, err := request.SendStream(t.Context())
				require.NoError(t, err)
				require.NoError(t, response.Close())
			}
			assert.Equal(t, before+test.wantSends, sends.Load())
			assert.Equal(t, int64(len(fileBody)), source.readBytes.Load())
			assert.False(t, source.closed.Load())
		})
	}

	for _, test := range []struct {
		name, encodedValue, mediaType string
		wantError                     error
	}{
		{name: "invalid query", encodedValue: "a%", mediaType: "application/json", wantError: ErrRequestCreationFailed},
		{name: "invalid media", encodedValue: "a%2Cb,c", mediaType: "json", wantError: ErrInvalidConfigValue},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := sends.Load()
			request, source := newRequest("/invalid", test.encodedValue, test.mediaType, true)
			_, previewErr := request.Preview(t.Context())
			assert.ErrorIs(t, previewErr, test.wantError)
			_, prepareErr := request.Prepare(t.Context(), PrepareOptions{})
			assert.ErrorIs(t, prepareErr, test.wantError)
			_, sendErr := request.Send(t.Context())
			assert.ErrorIs(t, sendErr, test.wantError)
			_, streamErr := request.SendStream(t.Context())
			assert.ErrorIs(t, streamErr, test.wantError)
			assert.Equal(t, before, sends.Load())
			assert.Zero(t, source.readBytes.Load())
			assert.False(t, source.closed.Load())
		})
	}
}

func TestRequestPreviewMultipartManifestIsDetachedAndNonConsuming(t *testing.T) {
	source := &previewMultipartReader{}
	body := NewMultipart().
		Field("z", "last").
		Field("a", "first").
		Field("a", "second").
		Boundary("requests-boundary").
		Part(FilePart{
			Field:       "upload",
			Filename:    "payload.txt",
			ContentType: "text/plain",
			Body:        source,
		}).
		Replayable(1024)

	preview, err := newTestClient(t).Post("https://example.com").Multipart(body).Preview(t.Context())

	require.NoError(t, err)
	assert.Equal(t, PreviewBodyMultipart, preview.Body().Kind())
	assert.Equal(t, "multipart/form-data", preview.Body().MediaType())
	assert.Equal(t, PreviewValuePresent, preview.Body().Presence())
	assert.True(t, preview.Body().Replayable())
	assert.True(t, preview.Body().ReplayabilityKnown())
	manifest := preview.Body().Multipart()
	require.NotNil(t, manifest)
	assert.Equal(t, PreviewValuePresent, manifest.Boundary().State())
	assert.Equal(t, "requests-boundary", manifest.Boundary().Value())

	fields := manifest.Fields()
	require.Len(t, fields, 2)
	assert.Equal(t, "a", fields[0].Name())
	assert.Len(t, fields[0].Values(), 2)
	assert.Equal(t, "z", fields[1].Name())
	assert.Equal(t, PreviewValueOmitted, fields[0].Values()[0].State())

	files := manifest.Files()
	require.Len(t, files, 1)
	assert.Equal(t, "upload", files[0].Field())
	assert.Equal(t, "payload.txt", files[0].Filename())
	assert.Equal(t, "text/plain", files[0].ContentType())
	assert.Zero(t, source.reads.Load())

	fields[0].values[0] = PreviewValue{state: PreviewValuePresent, value: "leak"}
	files[0].field = "mutated"
	second := preview.Body().Multipart()
	assert.Equal(t, PreviewValueOmitted, second.Fields()[0].Values()[0].State())
	assert.Equal(t, "upload", second.Files()[0].Field())
}

func TestRequestPreviewMultipartRejectsStaticInvalidityWithoutReadingParts(t *testing.T) {
	tests := []struct {
		name string
		body *Multipart
	}{
		{
			name: "negative replay limit",
			body: NewMultipart().Replayable(-1),
		},
		{
			name: "invalid boundary",
			body: NewMultipart().Boundary(strings.Repeat("x", 71)),
		},
		{
			name: "empty file field",
			body: NewMultipart().Part(FilePart{Filename: "payload.txt", Body: &previewMultipartReader{}}),
		},
		{
			name: "nil file body",
			body: NewMultipart().Part(FilePart{Field: "upload", Filename: "payload.txt"}),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			preview, err := newTestClient(t).Post("https://example.com").Multipart(test.body).Preview(t.Context())
			assert.Nil(t, preview)
			assert.ErrorIs(t, err, ErrInvalidConfigValue)
		})
	}

	var typedNil *previewMultipartReader
	preview, err := newTestClient(t).Post("https://example.com").
		Multipart(NewMultipart().Part(FilePart{Field: "upload", Body: typedNil})).
		Preview(t.Context())
	assert.Nil(t, preview)
	assert.ErrorIs(t, err, ErrInvalidConfigValue)
}

type previewMultipartReader struct {
	reads atomic.Int64
}

func (r *previewMultipartReader) Read([]byte) (int, error) {
	r.reads.Add(1)
	return 0, io.EOF
}

func TestMultipartDoesNotCloseBorrowedFilePartBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		require.NoError(t, err)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	source := newTrackingReadCloser("payload")
	body := NewMultipart().File("upload", "payload.txt", source)
	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").Multipart(body).Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.False(t, source.closed.Load())
}

func TestMultipartSourceReadErrorPreservesCause(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer server.Close()

	body := NewMultipart().File("upload", "payload.txt", failingReader{})
	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").Multipart(body).Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, errCodecRead)
}

func TestMultipartReplayableBuffersBody(t *testing.T) {
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseMultipartForm(10 << 20)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if diff := cmp.Diff([]string{"alice"}, r.MultipartForm.Value["user"]); diff != "" {
			t.Errorf("multipart form field mismatch (-want +got):\n%s", diff)
		}
		requestCount++
		if requestCount == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	body := NewMultipart().
		Field("user", "alice").
		FileString("avatar", "avatar.txt", "hello").
		Replayable(1024)

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
	)
	resp, err := client.Post("/").Multipart(body).Send(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, 2, requestCount)
	assert.Equal(t, 2, resp.Attempts())
}

func TestMultipartFileBytesUsesSnapshotAndCustomBoundary(t *testing.T) {
	t.Parallel()

	data := []byte("hello")
	body := NewMultipart().
		Boundary("requests-boundary").
		FileBytes("avatar", "avatar.txt", data).
		Replayable(1024)
	data[0] = 'j'

	reader, contentType, _, err := body.reader()
	require.NoError(t, err)
	assert.Contains(t, contentType, "boundary=requests-boundary")

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/upload", reader)
	require.NoError(t, err)
	request.Header.Set("Content-Type", contentType)
	require.NoError(t, request.ParseMultipartForm(1024))

	file, _, err := request.FormFile("avatar")
	require.NoError(t, err)
	defer file.Close() //nolint:errcheck // test cleanup closes temporary file

	got, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))
}

func TestMultipartReportsInvalidConfiguration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body *Multipart
	}{
		{
			name: "replay limit exceeded",
			body: NewMultipart().
				FileString("avatar", "avatar.txt", strings.Repeat("x", 20)).
				Replayable(10),
		},
		{
			name: "negative replay limit",
			body: NewMultipart().
				FileString("avatar", "avatar.txt", "hello").
				Replayable(-1),
		},
		{
			name: "missing part field",
			body: NewMultipart().
				Part(FilePart{Filename: "avatar.txt", Body: strings.NewReader("hello")}).
				Replayable(1024),
		},
		{
			name: "missing part body",
			body: NewMultipart().
				Part(FilePart{Field: "avatar", Filename: "avatar.txt"}).
				Replayable(1024),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, _, _, err := tc.body.reader()
			assert.ErrorIs(t, err, ErrInvalidConfigValue)
		})
	}
}

func TestMultipartReportsInvalidBoundary(t *testing.T) {
	t.Parallel()

	body := NewMultipart().
		Boundary(strings.Repeat("x", 71)).
		FileString("avatar", "avatar.txt", "hello")

	_, _, _, err := body.reader()
	require.Error(t, err)
}
