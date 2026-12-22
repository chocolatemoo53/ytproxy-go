package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.nadeko.net/Fijxu/ytproxy-go/internal/config"
	"git.nadeko.net/Fijxu/ytproxy-go/internal/httpc"
	"git.nadeko.net/Fijxu/ytproxy-go/internal/log"
	"git.nadeko.net/Fijxu/ytproxy-go/internal/metrics"
	"git.nadeko.net/Fijxu/ytproxy-go/internal/utils"
)

// Sessions whose URL googlevideo refused lately. Their requests are handed over
// to the companion straight away instead of being refused again first; the
// companion's fresh URLs carry a new session name, so they don't match.
var (
	refusedMu       sync.Mutex
	refusedSessions = map[string]time.Time{}
)

const refusedFor = 10 * time.Minute

func refusedRecently(session string) bool {
	refusedMu.Lock()
	defer refusedMu.Unlock()
	at, ok := refusedSessions[session]
	return ok && time.Since(at) < refusedFor
}

func markRefused(session string) {
	refusedMu.Lock()
	defer refusedMu.Unlock()
	if len(refusedSessions) > 5000 {
		for key, at := range refusedSessions {
			if time.Since(at) >= refusedFor {
				delete(refusedSessions, key)
			}
		}
	}
	refusedSessions[session] = time.Now()
}

func forbiddenChecker(resp *http.Response, w http.ResponseWriter) error {
	if resp.StatusCode == 403 {
		w.WriteHeader(403)
		responseText := `Forbidden 403
		Maybe Youtube blocked the IP of this proxy?`
		_, _ = io.WriteString(w, responseText)
		return fmt.Errorf("%s returned %d", resp.Request.Host, resp.StatusCode)
	}
	return nil
}

// hostFromServerParams is the googlevideo server a URL's fvip and mn params
// name ("r5---sn-abc.googlevideo.com"), or "" when they don't.
func hostFromServerParams(params url.Values) string {
	fvip := params.Get("fvip")
	mn, _, _ := strings.Cut(params.Get("mn"), ",")
	if !serverNumber.MatchString(fvip) || !serverName.MatchString(mn) {
		return ""
	}
	return "r" + fvip + "---" + mn + ".googlevideo.com"
}

var (
	serverNumber = regexp.MustCompile(`^[0-9]{1,2}$`)
	serverName   = regexp.MustCompile(`^sn-[a-z0-9-]+$`)
)

func checkRequest(w http.ResponseWriter, req *http.Request, params url.Values) bool {
	host := params.Get("host")

	parts := strings.Split(strings.ToLower(host), ".")
	if len(parts) < 2 {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, "Invalid hostname.")
		return true
	}

	domain := parts[len(parts)-2] + "." + parts[len(parts)-1]
	disallowed := true
	for _, value := range allowed_hosts {
		if domain == value {
			disallowed = false
			break
		}
	}

	if disallowed {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, "Non YouTube domains are not supported.")
		return true
	}

	expire, err := strconv.ParseInt(params.Get("expire"), 10, 64)
	if err != nil {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "Expire query string undefined")
		return true
	}

	// Prevent the process of already expired playbacks
	// since they will return 403 from googlevideo server
	if (expire - time.Now().Unix()) <= 0 {
		w.WriteHeader(403)
		_, _ = io.WriteString(w, "Videoplayback URL has expired.")
		return true
	}

	return false
}

// Send the user agent of the client the URL was issued to, named by its c and cver params
func doVideoplayback(req *http.Request) (*http.Response, error) {
	resp, err := httpc.Client.Do(req)
	var netErr net.Error
	if err != nil && errors.As(err, &netErr) && netErr.Timeout() && req.Context().Err() == nil {
		return httpc.Client.Do(req)
	}
	return resp, err
}

func setUserAgent(headers *http.Header, youtubeClient string, clientVersion string) {
	switch {
	// Native apps aren't on a youtube.com page, so they send no Origin or Referer
	case youtubeClient == "VISIONOS":
		headers.Set("User-Agent", constants.VisionosUserAgent)
		headers.Del("Origin")
		headers.Del("Referer")
	case youtubeClient == "ANDROID_VR":
		headers.Set("User-Agent", constants.AndroidVrUserAgent)
		headers.Del("Origin")
		headers.Del("Referer")
	case youtubeClient == "TVHTML5" && strings.HasPrefix(clientVersion, "5."):
		headers.Set("User-Agent", constants.TvSamsungUserAgent)
	case youtubeClient == "TVHTML5":
		headers.Set("User-Agent", constants.TvUserAgent)
	}
}

func processDecryptedQueryParams(structuredDecryptedQueryParams *[][]string, q *url.Values) {
	log.Logger.Debug().Msg("processing decrypted query parameters")
	for _, value := range *structuredDecryptedQueryParams {
		paramName := value[0]
		paramValue := value[1]
		log.Logger.Trace().Str(paramName, paramValue).Msg("setting decrypted query parameters")
		q.Set(value[0], value[1])
	}
}

func Videoplayback(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	q := req.URL.Query()

	if q.Get("enc") == "true" {
		encryptedData := q.Get("data")
		decryptedQueryParams, err := utils.DecryptQueryParams(encryptedData, config.Cfg.Companion.Secret_key)
		if err != nil {
			msg := "failed to decrypt query parameters"
			log.Logger.Error().Err(err).Msg(msg)
			http.Error(w, msg, http.StatusInternalServerError)
			return
		} else {
			log.Logger.Trace().Str("decryptedQueryParams", decryptedQueryParams).Msg("successfully decrypted the encrypted query parameters")
		}

		var structuredDecryptedQueryParams [][]string

		err = json.Unmarshal([]byte(decryptedQueryParams), &structuredDecryptedQueryParams)
		if err != nil {
			msg := "failed to parse decrypted query parameters"
			log.Logger.Error().Err(err).Msg(msg)
			http.Error(w, msg, http.StatusInternalServerError)
			return
		} else {
			log.Logger.Trace().Any("structuredDecryptedQueryParams", &structuredDecryptedQueryParams).Msg("successfully parsed decrypted query parameters")
		}

		q.Del("enc")
		q.Del("data")

		processDecryptedQueryParams(&structuredDecryptedQueryParams, &q)
	}

	// Apps that put the instance in place of googlevideo's host send no host
	// param; Invidious named the server from fvip and mn then
	if q.Get("host") == "" {
		q.Set("host", hostFromServerParams(q))
	}

	if checkRequest(w, req, q) {
		log.Logger.Debug().Msg("request didn't met required checks, closing")
		return
	}

	host := q.Get("host")
	title := q.Get("title")
	q.Del("host")
	q.Del("title")

	// The YouTube video id (set by the companion), only for the proxy: it
	// names the session, so everything for one video leaves from one address.
	session := q.Get("ytid")
	q.Del("ytid")
	q.Del("issuer")
	dialSession := session
	if dialSession == "" {
		dialSession = httpc.AddressSession(q.Get("ip"))
	}
	ctx := httpc.WithSession(req.Context(), dialSession)

	playbackSession := q.Get("ei")
	if playbackSession == "" {
		playbackSession = session
	}
	metrics.Playback.Seen(playbackSession, q.Get("itag"), q.Get("mime"), metrics.App(req.Header.Get("X-Client-App"), req.Header.Get("Origin"), req.Header.Get("Referer"), req.Header.Get("Sec-Fetch-Site")))

	// The companion's own /videoplayback asks YouTube for a fresh URL when one
	// is refused (another client, another address); a player sent here skips
	// that, so a refused request is handed over. Its `ytid` is the bare video id.
	canHandOver := config.Cfg.Companion.Fallback_path != "" && session != ""
	handOver := func() {
		fallback := req.URL.Query()
		fallback.Set("ytid", strings.SplitN(session, ".", 2)[0])
		http.Redirect(w, req, config.Cfg.Companion.Fallback_path+"/videoplayback?"+fallback.Encode(), http.StatusTemporaryRedirect)
	}
	if canHandOver && refusedRecently(session) {
		handOver()
		return
	}

	rangeHeader := req.Header.Get("range")
	var requestBytes string
	if rangeHeader != "" {
		requestBytes = strings.Split(rangeHeader, "=")[1]
	} else {
		requestBytes = ""
	}
	// googlevideo paces a long request to about the format's bitrate after a fast
	// start, so a 4K segment arrived as slowly as it plays: fetch it in pieces
	chunkFrom, chunkTo, chunked := chunkedRange(requestBytes, q.Get("clen"))
	chunked = chunked && req.Method == http.MethodGet && (rangeHeader != "" || q.Get("range") == "")

	cacheEntry := newVideoCacheEntry(req, q, host, title, chunkFrom, chunkTo)
	if cacheEntry != nil {
		if cacheEntry.serve(w) {
			return
		}
		cacheEntry.admit()
	}

	if chunked {
		q.Set("range", strconv.FormatInt(chunkFrom, 10)+"-"+strconv.FormatInt(chunkFrom+chunkSize-1, 10))
	} else if requestBytes != "" {
		q.Set("range", requestBytes)
	}

	path := req.URL.EscapedPath()

	proxyURL, err := url.Parse("https://" + host + path)
	if err != nil {
		log.Logger.Error().Err(err).Msg("failed to create proxy URL for /videoplayback request")
		http.Error(w, "failed to create proxy URL", http.StatusInternalServerError)
		return
	}

	proxyURL.RawQuery = q.Encode()

	postRequest, err := http.NewRequestWithContext(ctx, "GET", proxyURL.String(), nil)
	if err != nil {
		log.Logger.Error().Err(err).Msg("failed to create GET request")
		http.Error(w, "failed to create GET request", http.StatusInternalServerError)
		return
	}
	youtubeClient := q.Get("c")

	videoplaybackHeaders := defaultHeaders.Clone()
	log.Logger.Trace().Any("headers", videoplaybackHeaders).Msg("setting default headers for /videoplayback request")
	setUserAgent(&videoplaybackHeaders, youtubeClient, q.Get("cver"))
	postRequest.Header = videoplaybackHeaders

	key := edgeKey(proxyURL)
	usedEdge := false
	if edge := knownEdge(key, q.Get("range")); edge != nil {
		postRequest.URL = edge
		postRequest.Host = edge.Host
		usedEdge = true
	}
	redirected := false

	var resp *http.Response
	for i := 0; ; i++ {
		resp, err = doVideoplayback(postRequest)
		if usedEdge && (err != nil || resp.StatusCode < 200 || resp.StatusCode > 299) {
			if err == nil {
				resp.Body.Close()
			}
			forgetEdge(key)
			usedEdge = false
			postRequest.URL = proxyURL
			postRequest.Host = proxyURL.Host
			continue
		}
		if err != nil {
			log.Logger.Error().Err(err).Str("session", session).Dur("after", time.Since(start)).Msg("failed to do GET request")
			http.Error(w, "failed to do GET request to googlevideo", http.StatusBadGateway)
			return
		}
		location := resp.Header.Get("Location")
		if httpc.Client.CheckRedirect == nil || location == "" || resp.StatusCode < 300 || resp.StatusCode > 399 || i == 4 {
			break
		}
		resp.Body.Close()
		next, err := postRequest.URL.Parse(location)
		if err != nil {
			log.Logger.Error().Err(err).Str("session", session).Msg("googlevideo redirected to an invalid URL")
			http.Error(w, "googlevideo redirected to an invalid URL", http.StatusBadGateway)
			return
		}
		postRequest.URL = next
		postRequest.Host = next.Host
		redirected = true
	}
	if redirected && resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		rememberEdge(key, postRequest.URL)
	}
	// Before the 403 check: an unclosed body holds its HTTP/3 stream
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden && canHandOver {
		metrics.Metrics.RequestForbidden.Videoplayback.Inc()
		log.Logger.Warn().Str("session", session).Str("host", resp.Request.Host).Dur("after", time.Since(start)).Msg("googlevideo answered 403, handing over to the companion")
		markRefused(session)
		handOver()
		return
	}

	if err := forbiddenChecker(resp, w); err != nil {
		metrics.Metrics.RequestForbidden.Videoplayback.Inc()
		log.Logger.Warn().Str("session", session).Str("host", resp.Request.Host).Dur("after", time.Since(start)).Msg("googlevideo answered 403")
		return
	}

	utils.CopyHeadersNew(resp.Header, w.Header())
	chunked = chunked && resp.StatusCode == http.StatusOK
	if chunked {
		w.Header().Set("Content-Length", strconv.FormatInt(chunkTo-chunkFrom+1, 10))
	}

	if title != "" {
		content := "attachment; filename=\"" + url.PathEscape(title) + "\"; filename*=UTF-8''" + url.PathEscape(title)
		w.Header().Set("content-disposition", content)
	}

	if chunked && requestBytes != "" {
		total := q.Get("clen")
		if total == "" {
			total = "*"
		}
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(chunkFrom, 10)+"-"+strconv.FormatInt(chunkTo, 10)+"/"+total)
		w.WriteHeader(http.StatusPartialContent)
	}

	if !chunked && requestBytes != "" && resp.StatusCode == http.StatusOK {
		// check for range headers in the forms:
		// "bytes=0-" get full length from start
		// "bytes=500-" get full length from 500 bytes in
		// "bytes=500-1000" get 500 bytes starting from 500
		byteParts := strings.Split(requestBytes, "-")
		firstByte, lastByte := byteParts[0], byteParts[1]
		if lastByte != "" {
			clen := q.Get("clen")

			if clen == "" {
				w.Header().Add("content-range", "bytes "+requestBytes+"/*")
			} else {
				w.Header().Add("content-range", "bytes "+requestBytes+"/"+clen)
			}

			w.WriteHeader(206)
		} else {
			// i.e. "bytes=0-", "bytes=600-"
			// full size of content is able to be calculated, so a full Content-Range header can be constructed
			bytesReceived := resp.Header.Get("content-length")
			firstByteInt, _ := strconv.Atoi(firstByte)
			bytesReceivedInt, _ := strconv.Atoi(bytesReceived)
			// last byte should always be one less than the length
			totalContentLength := firstByteInt + bytesReceivedInt
			lastByte := totalContentLength - 1
			lastByteString := strconv.Itoa(lastByte)
			totalContentLengthString := strconv.Itoa(totalContentLength)
			w.Header().Add("content-range", "bytes "+firstByte+"-"+lastByteString+"/"+totalContentLengthString)
			if firstByte != "0" {
				// only part of the total content returned, 206
				w.WriteHeader(206)
			}
		}
	}

	if req.Method == "GET" && (resp.Header.Get("Content-Type") == "application/x-mpegurl" || resp.Header.Get("Content-Type") == "application/vnd.apple.mpegurl") {
		bytes, err := io.ReadAll(resp.Body)
		if err != nil {
			log.Logger.Error().Err(err).Msg("failed to read body")
			http.Error(w, "failed to read response body", http.StatusBadGateway)
			return
		}

		lines := strings.Split(string(bytes), "\n")
		reqUrl := resp.Request.URL
		for i := 0; i < len(lines); i++ {
			line := lines[i]
			if !strings.HasPrefix(line, "https://") && (strings.HasSuffix(line, ".m3u8") || strings.HasSuffix(line, ".ts")) {
				path := reqUrl.EscapedPath()
				path = path[0 : strings.LastIndex(path, "/")+1]
				line = "https://" + reqUrl.Hostname() + path + line
			}
			if strings.HasPrefix(line, "https://") {
				lines[i] = utils.RelativeUrl(line)
			}

			if manifest_re.MatchString(line) {
				url := manifest_re.FindStringSubmatch(line)[1]
				lines[i] = strings.Replace(line, url, utils.RelativeUrl(url), 1)
			}
		}

		_, _ = io.WriteString(w, strings.Join(lines, "\n"))
	} else {
		var body io.Writer = countingWriter{w}
		if cacheEntry != nil && resp.StatusCode == http.StatusOK {
			cacheWriter := cacheEntry.writer(body)
			defer cacheWriter.finish()
			body = cacheWriter
		}
		written, copyErr := io.Copy(body, countingReader{resp.Body})
		kind := "single"
		if chunked {
			kind = "chunked"
			written = chunkTo - chunkFrom + 1
			copyErr = copyChunks(ctx, body, resp.Request.URL, postRequest.Header, chunkFrom+chunkSize, chunkTo)
			if copyErr != nil {
				log.Logger.Warn().Err(copyErr).Str("session", session).Msg("failed to fetch the rest of a chunked range")
			}
		}
		if copyErr == nil {
			metrics.Metrics.VideoplaybackTransferSeconds.WithLabelValues(kind).Add(time.Since(start).Seconds())
			metrics.Metrics.VideoplaybackTransferBytes.WithLabelValues(kind).Add(float64(written))
		}
	}
}

const chunkSize = 2 << 20

type countingReader struct{ r io.Reader }

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	metrics.Metrics.VideoplaybackBytes.WithLabelValues("from_google").Add(float64(n))
	return n, err
}

type countingWriter struct{ w io.Writer }

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	metrics.Metrics.VideoplaybackBytes.WithLabelValues("to_viewer").Add(float64(n))
	return n, err
}

func chunkedRange(requestBytes, clen string) (from, to int64, ok bool) {
	size, sizeErr := strconv.ParseInt(clen, 10, 64)
	if requestBytes == "" {
		requestBytes = "0-"
	}
	first, last, found := strings.Cut(requestBytes, "-")
	if !found {
		return 0, 0, false
	}
	from, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if last == "" {
		if sizeErr != nil {
			return 0, 0, false
		}
		to = size - 1
	} else {
		to, err = strconv.ParseInt(last, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		if sizeErr == nil {
			to = min(to, size-1)
		}
	}
	return from, to, to-from+1 > chunkSize
}

// copyChunks writes bytes from-to of the URL, fetched chunkSize at a time with up
// to config.Cfg.Chunks_ahead requests in flight, in order.
func copyChunks(ctx context.Context, w io.Writer, base *url.URL, header http.Header, from, to int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		body []byte
		err  error
	}
	chunksAhead := max(config.Cfg.Chunks_ahead, 1)
	ahead := make(chan struct{}, chunksAhead)
	queue := make(chan chan result, chunksAhead)
	go func() {
		defer close(queue)
		for start := from; start <= to; start += chunkSize {
			select {
			case ahead <- struct{}{}:
			case <-ctx.Done():
				return
			}
			done := make(chan result, 1)
			queue <- done
			go func(start, end int64) {
				body, err := fetchChunk(ctx, base, header, start, end)
				done <- result{body, err}
			}(start, min(start+chunkSize-1, to))
		}
	}()
	for done := range queue {
		r := <-done
		<-ahead
		if r.err != nil {
			return r.err
		}
		if _, err := w.Write(r.body); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func fetchChunk(ctx context.Context, base *url.URL, header http.Header, start, end int64) ([]byte, error) {
	u := *base
	q := u.Query()
	q.Set("range", strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header = header
	resp, err := httpc.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("googlevideo answered %d for bytes %d-%d", resp.StatusCode, start, end)
	}
	body, err := io.ReadAll(countingReader{resp.Body})
	if err == nil && int64(len(body)) != end-start+1 {
		err = fmt.Errorf("got %d bytes for %d-%d", len(body), start, end)
	}
	return body, err
}

type edgeEntry struct {
	url     *url.URL
	expires time.Time
}

const edgeTTL = 10 * time.Minute

var edges = struct {
	sync.Mutex
	m map[string]edgeEntry
}{m: map[string]edgeEntry{}}

func withoutRange(u *url.URL) *url.URL {
	c := *u
	q := c.Query()
	q.Del("range")
	c.RawQuery = q.Encode()
	return &c
}

func edgeKey(u *url.URL) string {
	return withoutRange(u).String()
}

func rememberEdge(key string, final *url.URL) {
	now := time.Now()
	edges.Lock()
	defer edges.Unlock()
	if len(edges.m) >= 20000 {
		for k, e := range edges.m {
			if now.After(e.expires) {
				delete(edges.m, k)
			}
		}
	}
	edges.m[key] = edgeEntry{withoutRange(final), now.Add(edgeTTL)}
}

func knownEdge(key, rangeValue string) *url.URL {
	edges.Lock()
	e, ok := edges.m[key]
	if ok && time.Now().After(e.expires) {
		delete(edges.m, key)
		ok = false
	}
	edges.Unlock()
	if !ok {
		return nil
	}
	u := *e.url
	if rangeValue != "" {
		q := u.Query()
		q.Set("range", rangeValue)
		u.RawQuery = q.Encode()
	}
	return &u
}

func forgetEdge(key string) {
	edges.Lock()
	delete(edges.m, key)
	edges.Unlock()
}
