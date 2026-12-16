package routes

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.nadeko.net/Fijxu/ytproxy-go/internal/config"
	"git.nadeko.net/Fijxu/ytproxy-go/internal/log"
)

const (
	remuxMaxStart     = 24 * 60 * 60
	remuxWholeMax     = 64 << 20
	remuxWholeTimeout = 2 * time.Minute
	remuxWholeName    = "whole.mp4"
)

var (
	remuxSlots      = make(chan struct{}, 32)
	remuxWholeLocks sync.Map
)

var remuxFormats = map[string][]string{
	"webm": {"-f", "webm"},
	"mp4":  {"-f", "mp4", "-movflags", "frag_keyframe+empty_moov+default_base_moof"},
}

func remuxInput(raw string) (string, error) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(q.Get("host"), ".googlevideo.com") || q.Get("itag") == "" {
		return "", errors.New("not a googlevideo stream")
	}
	return q.Encode(), nil
}

func remuxArgs(req *http.Request, local string) ([]string, string, error) {
	q := req.URL.Query()
	format, ok := remuxFormats[q.Get("f")]
	if !ok {
		return nil, "", errors.New("unknown format")
	}
	video, err := remuxInput(q.Get("v"))
	if err != nil {
		return nil, "", err
	}
	audio, err := remuxInput(q.Get("a"))
	if err != nil {
		return nil, "", err
	}
	start, _ := strconv.Atoi(q.Get("t"))
	start = max(0, min(start, remuxMaxStart))
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	for _, input := range []string{video, audio} {
		if start > 0 {
			args = append(args, "-ss", strconv.Itoa(start))
		}
		args = append(args, "-readrate", "1.5", "-readrate_initial_burst", "20", "-i", local+input)
	}
	args = append(args, "-map", "0:v:0", "-map", "1:a:0", "-c", "copy")
	args = append(args, format...)
	return append(args, "pipe:1"), "video/" + q.Get("f"), nil
}

type flushWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	_ = f.rc.Flush()
	return n, err
}

func remuxWholeDir(q url.Values) (string, error) {
	var parts []string
	var total int64
	for _, key := range []string{"v", "a"} {
		input, err := url.ParseQuery(q.Get(key))
		if err != nil {
			return "", err
		}
		for _, name := range []string{"itag", "lmt", "clen"} {
			if !videoCacheDigits.MatchString(input.Get(name)) {
				return "", errors.New("missing " + name)
			}
			parts = append(parts, input.Get(name))
		}
		size, err := strconv.ParseInt(input.Get("clen"), 10, 64)
		if err != nil || size > remuxWholeMax {
			return "", errors.New("too large")
		}
		total += size
	}
	if total > remuxWholeMax {
		return "", errors.New("too large")
	}
	return filepath.Join(config.Cfg.Video_cache_dir, "whole_"+strings.Join(parts, "_")), nil
}

func remuxWholeArgs(q url.Values, local, output string) ([]string, error) {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	for _, key := range []string{"v", "a"} {
		input, err := remuxInput(q.Get(key))
		if err != nil {
			return nil, err
		}
		args = append(args, "-i", local+input)
	}
	return append(args, "-map", "0:v:0", "-map", "1:a:0", "-c", "copy", "-movflags", "+faststart", "-f", "mp4", output), nil
}

func buildRemuxWhole(dir, local string, q url.Values) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, videoCacheTempPrefix+"*")
	if err != nil {
		return err
	}
	temp.Close()
	defer os.Remove(temp.Name())
	args, err := remuxWholeArgs(q, local, temp.Name())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), remuxWholeTimeout)
	defer cancel()
	if err := exec.CommandContext(ctx, "ffmpeg", args...).Run(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(dir, remuxWholeName))
}

func remuxWhole(w http.ResponseWriter, req *http.Request, local string) {
	q := req.URL.Query()
	if config.Cfg.Video_cache_dir == "" || q.Get("f") != "mp4" {
		http.Error(w, "whole files are not available", http.StatusBadRequest)
		return
	}
	dir, err := remuxWholeDir(q)
	if err == nil {
		_, err = remuxWholeArgs(q, local, "")
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	path := filepath.Join(dir, remuxWholeName)
	value, _ := remuxWholeLocks.LoadOrStore(dir, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	file, err := os.Open(path)
	if err != nil {
		select {
		case remuxSlots <- struct{}{}:
			err = buildRemuxWhole(dir, local, q)
			<-remuxSlots
		default:
			err = errors.New("too many remuxes")
		}
		if err == nil {
			file, err = os.Open(path)
		}
	}
	lock.Unlock()
	remuxWholeLocks.Delete(dir)
	if err != nil {
		log.Logger.Warn().Err(err).Msg("whole remux failed")
		http.Error(w, "the video could not be prepared", http.StatusServiceUnavailable)
		return
	}
	defer file.Close()
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, req, "", time.Time{}, file)
}

func Remux(w http.ResponseWriter, req *http.Request) {
	local := "http://127.0.0.1:" + config.Cfg.Server.Port + "/videoplayback?"
	if req.URL.Query().Get("whole") == "1" {
		remuxWhole(w, req, local)
		return
	}
	args, contentType, err := remuxArgs(req, local)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	select {
	case remuxSlots <- struct{}{}:
		defer func() { <-remuxSlots }()
	default:
		http.Error(w, "too many remuxes", http.StatusServiceUnavailable)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	cmd := exec.CommandContext(req.Context(), "ffmpeg", args...)
	cmd.Stdout = flushWriter{w, rc}
	if err := cmd.Run(); err != nil && req.Context().Err() == nil {
		log.Logger.Warn().Err(err).Msg("remux ended early")
	}
}
