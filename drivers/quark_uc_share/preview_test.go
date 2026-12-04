package quark_uc_share

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	quark "github.com/OpenListTeam/OpenList/v4/drivers/quark_uc"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// UC 免转存取链:UC 把匿名 /file/download 收紧为「游客仅允许取单张图片直链」
// (HTTP 401 code 31001 "require login [pc web guest only allows single image]",线上日志 2026-11-27 起),
// 改走分享页富文本预览接口(对齐摸鱼 2026-11-29)。文件大小取自线上样本(302,439,121 字节)。
const (
	ucPreviewFileSize = 302439121
	ucPlaceholderSize = 15344639 // 摸鱼 11-29 版 Z0.U 钉死的占位视频大小
)

const ucGuestOnlyMessage = "require login [pc web guest only allows single image]"

func newUCShareForPreview(srvURL string) *QuarkUCShare {
	return &QuarkUCShare{
		Addition: Addition{ShareId: "pwd1", ShareToken: "st-ok"},
		config:   driver.Config{Name: "UCShare"},
		conf:     Conf{ua: "ua", referer: "https://drive.uc.cn", api: srvURL, pr: "UCBrowser"},
	}
}

func ucPreviewJSON(srvURL, name string, size int64) string {
	return fmt.Sprintf(`{"status":200,"code":0,"message":"ok","data":{"file_name":%q,"size":%d,"format_type":null,"download_url":"%s/cdn/%s"}}`,
		name, size, srvURL, name)
}

// previewFixture 搭一套 UC 分享端点桩:预览/下载接口的响应由各用例定制,直链按 cdnTotal 回 Range 探活。
type previewFixture struct {
	srvURL            string
	previews          atomic.Int32
	downloads         atomic.Int32
	probes            atomic.Int32
	gotQuery          url.Values
	gotCookie         string
	gotDownloadCookie string
	gotProbe          *http.Request
	cdnTotal          int64
	cdnStatus         int
}

func newPreviewFixture(t *testing.T, preview func(f *previewFixture, call int32, w http.ResponseWriter), download func(w http.ResponseWriter)) *previewFixture {
	t.Helper()
	f := &previewFixture{cdnTotal: ucPreviewFileSize, cdnStatus: http.StatusPartialContent}
	mux := http.NewServeMux()
	mux.HandleFunc("/share/sharepage/rich_text/preview", func(w http.ResponseWriter, r *http.Request) {
		call := f.previews.Add(1)
		f.gotQuery = r.URL.Query()
		f.gotCookie = r.Header.Get("Cookie")
		preview(f, call, w)
	})
	mux.HandleFunc("/file/download", func(w http.ResponseWriter, r *http.Request) {
		f.downloads.Add(1)
		f.gotDownloadCookie = r.Header.Get("Cookie")
		download(w)
	})
	mux.HandleFunc("/share/sharepage/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":200,"code":0,"message":"ok","data":{"stoken":"st-ok"}}`))
	})
	mux.HandleFunc("/share/sharepage/detail", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"status":200,"code":0,"message":"ok","metadata":{"_total":1},"data":{"list":[{"fid":"fid1","share_fid_token":"ftok2","pdir_fid":"pdir1","file_name":"a.mkv","file_type":1,"size":%d}]}}`, ucPreviewFileSize)
	})
	mux.HandleFunc("/cdn/", func(w http.ResponseWriter, r *http.Request) {
		f.probes.Add(1)
		f.gotProbe = r
		if f.cdnStatus != http.StatusPartialContent {
			w.WriteHeader(f.cdnStatus)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-1/"+itoa64(f.cdnTotal))
		w.WriteHeader(http.StatusPartialContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.srvURL = srv.URL
	return f
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write([]byte(body))
}

func TestResolveShareDirectLink_UCPrefersPreview(t *testing.T) {
	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			writeJSON(w, 200, ucPreviewJSON(f.srvURL, "a.mkv", ucPreviewFileSize))
		},
		func(w http.ResponseWriter) {
			writeJSON(w, 401, `{"status":401,"code":31001,"message":"`+ucGuestOnlyMessage+`"}`)
		})
	d := newUCShareForPreview(f.srvURL)
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.mkv", Size: ucPreviewFileSize}

	link, err := resolveShareDirectLink(d, file)
	if err != nil {
		t.Fatalf("resolveShareDirectLink: %v", err)
	}
	if f.previews.Load() != 1 || f.downloads.Load() != 0 {
		t.Fatalf("expected preview only, got previews=%d downloads=%d", f.previews.Load(), f.downloads.Load())
	}
	want := map[string]string{"pwd_id": "pwd1", "stoken": "st-ok", "fid": "fid1", "fid_token": "ftok1", "pr": "UCBrowser", "fr": "pc"}
	for k, v := range want {
		if got := f.gotQuery.Get(k); got != v {
			t.Errorf("preview query %s = %q, want %q", k, got, v)
		}
	}
	if f.gotCookie != "" {
		t.Errorf("preview must be anonymous, got Cookie %q", f.gotCookie)
	}
	cd := f.srvURL + "/cdn/a.mkv"
	if link.URL != cd+"#x-referer=raw" {
		t.Errorf("link URL = %q", link.URL)
	}
	if got := link.Header.Get("Referer"); got != cd+`\ ` {
		t.Errorf("link Referer = %q, want magic referer", got)
	}
	// 探活请求携带的正是返回给播放器的头 + Range。
	if f.probes.Load() != 1 {
		t.Fatalf("expected one range probe, got %d", f.probes.Load())
	}
	// 魔法 Referer 的作用在反斜杠;末尾空格会被 HTTP 服务端裁掉,比较时忽略。
	if h := f.gotProbe.Header; h.Get("Range") != "bytes=0-1" || strings.TrimSpace(h.Get("Referer")) != cd+`\` || h.Get("User-Agent") != "ua" || h.Get("Accept-Encoding") != "identity" {
		t.Errorf("probe headers = %v", h)
	}
}

func TestResolveShareDirectLink_UCPreviewFailFallsBackToDownload(t *testing.T) {
	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			writeJSON(w, 500, `{"status":500,"code":1,"message":"boom"}`)
		},
		func(w http.ResponseWriter) {
			writeJSON(w, 401, `{"status":401,"code":31001,"message":"`+ucGuestOnlyMessage+`"}`)
		})
	d := newUCShareForPreview(f.srvURL)
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.mkv", Size: ucPreviewFileSize}

	_, err := resolveShareDirectLink(d, file)
	if err == nil || !strings.Contains(err.Error(), "require login") {
		t.Fatalf("expected /file/download error after preview failure, got %v", err)
	}
	if f.previews.Load() != 1 || f.downloads.Load() != 1 {
		t.Fatalf("expected preview then download fallback, got previews=%d downloads=%d", f.previews.Load(), f.downloads.Load())
	}
}

// 预览直链是占位视频(总长 ≠ 文件大小)或已被风控(非 2xx)时,不得当成真链返回。
func TestResolveShareDirectLink_UCPreviewRejectsBadLink(t *testing.T) {
	for name, tc := range map[string]struct {
		total  int64
		status int
	}{
		"placeholder": {ucPlaceholderSize, http.StatusPartialContent},
		"forbidden":   {ucPreviewFileSize, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPreviewFixture(t,
				func(f *previewFixture, call int32, w http.ResponseWriter) {
					writeJSON(w, 200, ucPreviewJSON(f.srvURL, "a.mkv", ucPreviewFileSize))
				},
				func(w http.ResponseWriter) {
					writeJSON(w, 401, `{"status":401,"code":31001,"message":"`+ucGuestOnlyMessage+`"}`)
				})
			f.cdnTotal, f.cdnStatus = tc.total, tc.status
			d := newUCShareForPreview(f.srvURL)
			file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.mkv", Size: ucPreviewFileSize}

			link, err := resolveShareDirectLink(d, file)
			if err == nil || link != nil {
				t.Fatalf("expected error for %s link, got link=%v err=%v", name, link, err)
			}
			if f.probes.Load() != 1 || f.downloads.Load() != 1 {
				t.Fatalf("expected probe then download fallback, got probes=%d downloads=%d", f.probes.Load(), f.downloads.Load())
			}
		})
	}
}

// stoken / fid_token 失效时刷新凭据后重试预览一次(对齐摸鱼 n0→p0)。
func TestResolveShareDirectLink_UCPreviewRetriesWithRefreshedToken(t *testing.T) {
	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			if call == 1 {
				writeJSON(w, 400, `{"status":400,"code":50052,"message":"token [st invalid,code:50052]"}`)
				return
			}
			writeJSON(w, 200, ucPreviewJSON(f.srvURL, "a.mkv", ucPreviewFileSize))
		},
		func(w http.ResponseWriter) {
			writeJSON(w, 401, `{"status":401,"code":31001,"message":"`+ucGuestOnlyMessage+`"}`)
		})
	d := newUCShareForPreview(f.srvURL)
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.mkv", Size: ucPreviewFileSize}

	link, err := resolveShareDirectLink(d, file)
	if err != nil {
		t.Fatalf("resolveShareDirectLink: %v", err)
	}
	if f.previews.Load() != 2 || f.downloads.Load() != 0 {
		t.Fatalf("expected preview retry without download, got previews=%d downloads=%d", f.previews.Load(), f.downloads.Load())
	}
	if got := f.gotQuery.Get("fid_token"); got != "ftok2" {
		t.Errorf("retry fid_token = %q, want refreshed ftok2", got)
	}
	if !strings.HasSuffix(link.URL, "/cdn/a.mkv#x-referer=raw") {
		t.Errorf("link URL = %q", link.URL)
	}
}

func TestProbeShareDirectLink(t *testing.T) {
	var hits atomic.Int32
	var gotPath, gotRange, gotReferer string
	var total int64 = ucPreviewFileSize
	var status = http.StatusPartialContent
	var noRange bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath, gotRange, gotReferer = r.URL.Path, r.Header.Get("Range"), r.Header.Get("Referer")
		if status != http.StatusPartialContent {
			w.WriteHeader(status)
			return
		}
		if !noRange {
			w.Header().Set("Content-Range", "bytes 0-1/"+itoa64(total))
		}
		w.WriteHeader(http.StatusPartialContent)
	}))
	t.Cleanup(srv.Close)
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()

	magic := srv.URL + "/a.mkv"
	link := func(u string) *model.Link {
		return &model.Link{
			URL: u + "#x-referer=raw",
			Header: http.Header{
				"User-Agent":      []string{"ua"},
				"Referer":         []string{magic + `\ `},
				"Accept-Encoding": []string{"identity"},
			},
		}
	}

	if err := probeShareDirectLink(link(srv.URL+"/a.mkv"), ucPreviewFileSize); err != nil {
		t.Errorf("matching total: unexpected error %v", err)
	}
	if gotPath != "/a.mkv" || gotRange != "bytes=0-1" || strings.TrimSpace(gotReferer) != magic+`\` {
		t.Errorf("probe request = path %q range %q referer %q (fragment must be stripped)", gotPath, gotRange, gotReferer)
	}

	total = ucPlaceholderSize
	if err := probeShareDirectLink(link(srv.URL+"/a.mkv"), ucPreviewFileSize); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Errorf("placeholder total: want size mismatch error, got %v", err)
	}

	total = ucPreviewFileSize
	status = http.StatusForbidden
	if err := probeShareDirectLink(link(srv.URL+"/a.mkv"), ucPreviewFileSize); err == nil || !strings.Contains(err.Error(), "http 403") {
		t.Errorf("403: want probe http error, got %v", err)
	}

	status, noRange = http.StatusPartialContent, true
	if err := probeShareDirectLink(link(srv.URL+"/a.mkv"), ucPreviewFileSize); err != nil {
		t.Errorf("missing Content-Range must not fail: %v", err)
	}

	// 传输层错误不判失败(宁可用真链也不误杀进转存路径)。
	if err := probeShareDirectLink(link(closed.URL+"/a.mkv"), ucPreviewFileSize); err != nil {
		t.Errorf("transport error must not fail: %v", err)
	}

	// 不满足探测条件时不发请求:大小未知 / m3u8 转码流 / 空链。
	before := hits.Load()
	if err := probeShareDirectLink(link(srv.URL+"/a.mkv"), 0); err != nil {
		t.Errorf("unknown size: %v", err)
	}
	if err := probeShareDirectLink(link(srv.URL+"/a.m3u8"), ucPreviewFileSize); err != nil {
		t.Errorf("m3u8: %v", err)
	}
	if err := probeShareDirectLink(&model.Link{URL: ""}, ucPreviewFileSize); err == nil || err.Error() != "empty link" {
		t.Errorf("empty link: want error, got %v", err)
	}
	if hits.Load() != before {
		t.Errorf("no request expected when probing is skipped, hits %d -> %d", before, hits.Load())
	}
}

// 公共 base.RestyClient 自带 cookie jar:同域(127.0.0.1)此前响应种下的 Cookie 不得粘到
// 匿名预览请求与探活请求上,否则带着非会员账号的 __puus 又会被换成占位视频。
func TestResolveShareDirectLink_UCPreviewIgnoresSharedCookieJar(t *testing.T) {
	// 共享客户端的 jar 换成临时的,用例结束后还原,种下的 Cookie 不泄漏给其他用例。
	origJar := base.RestyClient.GetClient().Jar
	tmpJar, _ := cookiejar.New(nil)
	base.RestyClient.SetCookieJar(tmpJar)
	t.Cleanup(func() { base.RestyClient.SetCookieJar(origJar) })

	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "__puus=leaked; Path=/")
	}))
	t.Cleanup(seed.Close)
	if _, err := base.RestyClient.R().Get(seed.URL + "/seed"); err != nil {
		t.Fatalf("seed shared jar: %v", err)
	}

	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			writeJSON(w, 200, ucPreviewJSON(f.srvURL, "a.mkv", ucPreviewFileSize))
		},
		func(w http.ResponseWriter) { writeJSON(w, 500, `{"status":500,"code":1,"message":"boom"}`) })
	d := newUCShareForPreview(f.srvURL)
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.mkv", Size: ucPreviewFileSize}

	if _, err := resolveShareDirectLink(d, file); err != nil {
		t.Fatalf("resolveShareDirectLink: %v", err)
	}
	if f.gotCookie != "" || f.gotProbe.Header.Get("Cookie") != "" {
		t.Errorf("preview/probe must stay anonymous, got preview Cookie %q probe Cookie %q", f.gotCookie, f.gotProbe.Header.Get("Cookie"))
	}
}

// ---- 夸克 ----
// 匿名 /file/download 对夸克同样只放行单张图片(2026-12-04 实测 HTTP 401 code 31001,同 UC),
// 富文本预览接口则对游客放行任意大小文件(drive/drive-pc、fr=h5/pc、Referer 任意组合都成功)。

// isolateCookieJar 把公共 base.RestyClient 的 cookie jar 换成空的,用例结束后还原:
// jar 不按端口隔离,其他用例的桩服务种下的 __puus 会粘到本用例的请求上,干扰 Cookie 断言。
func isolateCookieJar(t *testing.T) {
	t.Helper()
	origJar := base.RestyClient.GetClient().Jar
	tmpJar, _ := cookiejar.New(nil)
	base.RestyClient.SetCookieJar(tmpJar)
	t.Cleanup(func() { base.RestyClient.SetCookieJar(origJar) })
}

// newQuarkShareForPreview 构造无主账号的夸克分享驱动:夸克 PC 端点与主账号查找都是包级 var,
// 这里指到桩服务 / 固定返回 nil,用例结束后还原。
func newQuarkShareForPreview(t *testing.T, srvURL string) *QuarkUCShare {
	t.Helper()
	isolateCookieJar(t)
	origPcApi, origMaster := quarkPcApi, masterAccount
	quarkPcApi = srvURL
	masterAccount = func(*QuarkUCShare) *quark.QuarkOrUC { return nil }
	t.Cleanup(func() { quarkPcApi, masterAccount = origPcApi, origMaster })
	return &QuarkUCShare{
		Addition: Addition{ShareId: "pwd1", ShareToken: "st-ok"},
		config:   driver.Config{Name: "QuarkShare"},
		conf:     Conf{ua: "ua", referer: "https://pan.quark.cn", api: srvURL, pr: "ucpro"},
	}
}

func TestResolveShareDirectLink_QuarkWithoutMasterPrefersPreview(t *testing.T) {
	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			writeJSON(w, 200, ucPreviewJSON(f.srvURL, "a.iso", ucPreviewFileSize))
		},
		func(w http.ResponseWriter) {
			writeJSON(w, 401, `{"status":401,"code":31001,"message":"`+ucGuestOnlyMessage+`"}`)
		})
	d := newQuarkShareForPreview(t, f.srvURL)
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.iso", Size: ucPreviewFileSize}

	link, err := resolveShareDirectLink(d, file)
	if err != nil {
		t.Fatalf("resolveShareDirectLink: %v", err)
	}
	if f.previews.Load() != 1 || f.downloads.Load() != 0 {
		t.Fatalf("expected preview only, got previews=%d downloads=%d", f.previews.Load(), f.downloads.Load())
	}
	want := map[string]string{"pwd_id": "pwd1", "stoken": "st-ok", "fid": "fid1", "fid_token": "ftok1", "pr": "ucpro", "fr": "pc"}
	for k, v := range want {
		if got := f.gotQuery.Get(k); got != v {
			t.Errorf("preview query %s = %q, want %q", k, got, v)
		}
	}
	if f.gotCookie != "" {
		t.Errorf("preview must be anonymous, got Cookie %q", f.gotCookie)
	}
	cd := f.srvURL + "/cdn/a.iso"
	if link.URL != cd+"#x-referer=raw" {
		t.Errorf("link URL = %q", link.URL)
	}
	if got := link.Header.Get("Referer"); got != cd+`\ ` {
		t.Errorf("link Referer = %q, want magic referer", got)
	}
	// 探活沿用返回给播放器的头(夸克 UA + 魔法 Referer),且保持匿名。
	if h := f.gotProbe.Header; h.Get("Range") != "bytes=0-1" || h.Get("User-Agent") != "ua" || h.Get("Cookie") != "" {
		t.Errorf("probe headers = %v", h)
	}
}

// 夸克有主账号:游客预览直链被 CDN 按连接限速 ~100KB/s,远慢于带账号 Cookie 的 /file/download,
// 必须保持 /file/download 在前、不先走预览。
func TestResolveShareDirectLink_QuarkWithMasterKeepsAccountDownloadFirst(t *testing.T) {
	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			writeJSON(w, 200, ucPreviewJSON(f.srvURL, "a.iso", ucPreviewFileSize))
		},
		func(w http.ResponseWriter) {
			writeJSON(w, 500, `{"status":500,"code":1,"message":"boom"}`)
		})
	d := newQuarkShareForPreview(t, f.srvURL)
	master := &quark.QuarkOrUC{}
	master.Cookie = "__puus=acc; a=1"
	masterAccount = func(*QuarkUCShare) *quark.QuarkOrUC { return master }
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.iso", Size: ucPreviewFileSize}

	_, err := resolveShareDirectLink(d, file)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected /file/download error, got %v", err)
	}
	if f.downloads.Load() != 1 || f.previews.Load() != 0 {
		t.Fatalf("expected account download only, got downloads=%d previews=%d", f.downloads.Load(), f.previews.Load())
	}
	if f.gotDownloadCookie != master.Cookie {
		t.Errorf("download Cookie = %q, want master account cookie %q", f.gotDownloadCookie, master.Cookie)
	}
}

// 夸克无主账号且预览失败:回落匿名 /file/download(不借任何账号 Cookie),其失败原样上抛。
func TestResolveShareDirectLink_QuarkPreviewFailFallsBackToAnonymousDownload(t *testing.T) {
	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			writeJSON(w, 500, `{"status":500,"code":1,"message":"boom"}`)
		},
		func(w http.ResponseWriter) {
			writeJSON(w, 401, `{"status":401,"code":31001,"message":"`+ucGuestOnlyMessage+`"}`)
		})
	d := newQuarkShareForPreview(t, f.srvURL)
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.iso", Size: ucPreviewFileSize}

	_, err := resolveShareDirectLink(d, file)
	if err == nil || !strings.Contains(err.Error(), "require login") {
		t.Fatalf("expected anonymous /file/download error after preview failure, got %v", err)
	}
	if f.previews.Load() != 1 || f.downloads.Load() != 1 {
		t.Fatalf("expected preview then download fallback, got previews=%d downloads=%d", f.previews.Load(), f.downloads.Load())
	}
	if f.gotDownloadCookie != "" {
		t.Errorf("download must stay anonymous without master account, got Cookie %q", f.gotDownloadCookie)
	}
}

// 夸克预览遇 stoken / fid_token 失效:与 UC 同样刷新凭据后重试一次。
func TestResolveShareDirectLink_QuarkPreviewRetriesWithRefreshedToken(t *testing.T) {
	f := newPreviewFixture(t,
		func(f *previewFixture, call int32, w http.ResponseWriter) {
			if call == 1 {
				writeJSON(w, 400, `{"status":400,"code":50052,"message":"token [st invalid,code:50052]"}`)
				return
			}
			writeJSON(w, 200, ucPreviewJSON(f.srvURL, "a.iso", ucPreviewFileSize))
		},
		func(w http.ResponseWriter) {
			writeJSON(w, 401, `{"status":401,"code":31001,"message":"`+ucGuestOnlyMessage+`"}`)
		})
	d := newQuarkShareForPreview(t, f.srvURL)
	file := &model.Object{ID: "fid1-ftok1-pdir1", Name: "a.iso", Size: ucPreviewFileSize}

	link, err := resolveShareDirectLink(d, file)
	if err != nil {
		t.Fatalf("resolveShareDirectLink: %v", err)
	}
	if f.previews.Load() != 2 || f.downloads.Load() != 0 {
		t.Fatalf("expected preview retry without download, got previews=%d downloads=%d", f.previews.Load(), f.downloads.Load())
	}
	if got := f.gotQuery.Get("fid_token"); got != "ftok2" {
		t.Errorf("retry fid_token = %q, want refreshed ftok2", got)
	}
	if !strings.HasSuffix(link.URL, "/cdn/a.iso#x-referer=raw") {
		t.Errorf("link URL = %q", link.URL)
	}
}
