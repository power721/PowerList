package quark_uc_share

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/cache"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

// TestMain 补齐 base.RestyClient(生产由 InitClient 初始化,裸测试环境为 nil;
// 不用 NewRestyClient 是因为它读未初始化的 conf.Conf 会 panic)。
func TestMain(m *testing.M) {
	if base.RestyClient == nil {
		base.RestyClient = resty.New()
	}
	m.Run()
}

// 占位视频实测数据(2026-09-27,分享 4e5025d305e04「X仙逆4K」127~4K.mp4):
// 真文件 870,963,162 字节,非 VIP 账号转存直链(checkplay)回 15,340,287 字节占位 MP4。
const (
	placeholderTotal = 15340287
	realFileSize     = 870963162
)

func newPlaceholderServer(tb testing.TB) *httptest.Server {
	tb.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/placeholder", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-0/"+itoa64(placeholderTotal))
		w.WriteHeader(http.StatusPartialContent)
	})
	mux.HandleFunc("/real", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-0/"+itoa64(realFileSize))
		w.WriteHeader(http.StatusPartialContent)
	})
	mux.HandleFunc("/no-total", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
	})
	mux.HandleFunc("/error", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	tb.Cleanup(srv.Close)
	return srv
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestProbeLinkIsPlaceholder(t *testing.T) {
	srv := newPlaceholderServer(t)
	header := http.Header{"User-Agent": []string{"test-ua"}}

	cases := []struct {
		name   string
		url    string
		link   *model.Link
		expect bool
	}{
		{name: "总长与文件不符判占位", url: srv.URL + "/placeholder", link: &model.Link{URL: srv.URL + "/placeholder", Header: header}, expect: true},
		{name: "总长与文件一致放行", url: srv.URL + "/real", link: &model.Link{URL: srv.URL + "/real", Header: header}, expect: false},
		{name: "缺 Content-Range 不判占位", url: srv.URL + "/no-total", link: &model.Link{URL: srv.URL + "/no-total", Header: header}, expect: false},
		{name: "探测请求失败不判占位", url: srv.URL + "/error", link: &model.Link{URL: srv.URL + "/error", Header: header}, expect: false},
		{name: "URL 片段标记剥除后探测", url: srv.URL + "/placeholder", link: &model.Link{URL: srv.URL + "/placeholder#storageId=7", Header: header}, expect: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := probeLinkIsPlaceholder(context.Background(), c.link, realFileSize); got != c.expect {
				t.Fatalf("probeLinkIsPlaceholder(%s) = %v, want %v", c.url, got, c.expect)
			}
		})
	}

	var m3u8Hits atomic.Int64
	m3u8 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m3u8Hits.Add(1)
		w.Header().Set("Content-Range", "bytes 0-0/"+itoa64(placeholderTotal))
		w.WriteHeader(http.StatusPartialContent)
	}))
	defer m3u8.Close()

	if probeLinkIsPlaceholder(context.Background(), &model.Link{URL: m3u8.URL + "/v.m3u8", Header: header}, realFileSize) {
		t.Fatal("转码流(.m3u8)不应参与占位探测")
	}
	if probeLinkIsPlaceholder(context.Background(), &model.Link{URL: m3u8.URL + "/stream", ContentLength: 12345, Header: header}, realFileSize) {
		t.Fatal("带 ContentLength 的转码链不应参与占位探测")
	}
	if m3u8Hits.Load() != 0 {
		t.Fatalf("转码链不应发起探测请求,got %d hits", m3u8Hits.Load())
	}

	if probeLinkIsPlaceholder(context.Background(), nil, realFileSize) ||
		probeLinkIsPlaceholder(context.Background(), &model.Link{URL: "", Header: header}, realFileSize) ||
		probeLinkIsPlaceholder(context.Background(), &model.Link{URL: srv.URL + "/placeholder", Header: header}, 0) {
		t.Fatal("nil 链/空 URL/未知大小不应判占位")
	}
}

func TestRejectUCPlaceholder(t *testing.T) {
	origProbe := probeLinkIsPlaceholder
	t.Cleanup(func() { probeLinkIsPlaceholder = origProbe })

	uc := &QuarkUCShare{config: driver.Config{Name: "UCShare"}}
	quark := &QuarkUCShare{config: driver.Config{Name: "QuarkShare"}}
	link := &model.Link{URL: "https://cdn.example/file.mp4"}

	probeLinkIsPlaceholder = func(ctx context.Context, l *model.Link, size int64) bool { return true }
	if err := uc.rejectUCPlaceholder(context.Background(), link, realFileSize); !errors.Is(err, errUCPlaceholderLink) {
		t.Fatalf("UC 占位链应被拒绝,got %v", err)
	}
	if err := quark.rejectUCPlaceholder(context.Background(), link, realFileSize); err != nil {
		t.Fatalf("夸克不适用占位探测,got %v", err)
	}

	probeLinkIsPlaceholder = func(ctx context.Context, l *model.Link, size int64) bool { return false }
	if err := uc.rejectUCPlaceholder(context.Background(), link, realFileSize); err != nil {
		t.Fatalf("真链应放行,got %v", err)
	}
	if err := uc.rejectUCPlaceholder(context.Background(), nil, realFileSize); err != nil {
		t.Fatalf("nil 链应放行,got %v", err)
	}
}

// stubLinkVars 复用现有测试的替换模式:隔离免转存/转存解析器、缓存与多账号开关,
// 避免未初始化的 op/setting 在测试里死锁。
func stubLinkVars(t *testing.T, direct func(d *QuarkUCShare, file model.Obj) (*model.Link, error), resolve func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) (*model.Link, error)) (directCalls, resolveCalls *atomic.Int64) {
	t.Helper()
	stubMultiSourceDisabled(t)
	origDirect, origResolve := resolveShareDirectLink, resolveQuarkUCShareLink
	quarkUCShareLinkCache = cache.NewKeyedCache[*model.Link](time.Hour)
	directCalls, resolveCalls = &atomic.Int64{}, &atomic.Int64{}
	resolveShareDirectLink = func(d *QuarkUCShare, file model.Obj) (*model.Link, error) {
		directCalls.Add(1)
		if direct == nil {
			return nil, errors.New("direct disabled")
		}
		return direct(d, file)
	}
	resolveQuarkUCShareLink = func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) (*model.Link, error) {
		resolveCalls.Add(1)
		if resolve == nil {
			return nil, errors.New("resolve disabled")
		}
		return resolve(ctx, d, file, args)
	}
	t.Cleanup(func() {
		resolveShareDirectLink = origDirect
		resolveQuarkUCShareLink = origResolve
	})
	return directCalls, resolveCalls
}

func TestLink_ShareDirectPreferredOverTransfer(t *testing.T) {
	for _, name := range []string{"UCShare", "QuarkShare"} {
		t.Run(name, func(t *testing.T) {
			directCalls, resolveCalls := stubLinkVars(t,
				func(d *QuarkUCShare, file model.Obj) (*model.Link, error) {
					return &model.Link{URL: "https://share-direct.example/" + file.GetName()}, nil
				},
				func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) (*model.Link, error) {
					return &model.Link{URL: "https://transfer.example/" + file.GetName()}, nil
				})
			d := &QuarkUCShare{Addition: Addition{ShareToken: "st"}, config: driver.Config{Name: name}}
			file := &model.Object{ID: "fid-tok-pid", Name: "127~4K.mp4"}

			link, err := d.Link(context.Background(), file, model.LinkArgs{})
			if err != nil {
				t.Fatalf("Link: %v", err)
			}
			if link.URL != "https://share-direct.example/127~4K.mp4" {
				t.Fatalf("应返回免转存直链,got %s", link.URL)
			}
			if directCalls.Load() != 1 || resolveCalls.Load() != 0 {
				t.Fatalf("免转存应优先且只调一次(direct=%d resolve=%d),不应走转存", directCalls.Load(), resolveCalls.Load())
			}
		})
	}
}

func TestLink_ShareDirectFailFallsBackToTransfer(t *testing.T) {
	directCalls, resolveCalls := stubLinkVars(t,
		func(d *QuarkUCShare, file model.Obj) (*model.Link, error) {
			return nil, errors.New("share direct fail")
		},
		func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) (*model.Link, error) {
			return &model.Link{URL: "https://transfer.example/fallback"}, nil
		})
	d := &QuarkUCShare{Addition: Addition{ShareToken: "st"}, config: driver.Config{Name: "UCShare"}}
	file := &model.Object{ID: "fid-tok-pid", Name: "v.mp4"}

	link, err := d.Link(context.Background(), file, model.LinkArgs{})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if link.URL != "https://transfer.example/fallback" {
		t.Fatalf("免转存失败应回退转存,got %s", link.URL)
	}
	if directCalls.Load() != 1 || resolveCalls.Load() != 1 {
		t.Fatalf("direct=%d resolve=%d, want 1/1", directCalls.Load(), resolveCalls.Load())
	}
}

func TestLink_ShareDirectDisabledKeepsTransfer(t *testing.T) {
	directCalls, resolveCalls := stubLinkVars(t,
		func(d *QuarkUCShare, file model.Obj) (*model.Link, error) {
			return &model.Link{URL: "https://share-direct.example/on"}, nil
		},
		func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) (*model.Link, error) {
			return &model.Link{URL: "https://transfer.example/on"}, nil
		})
	// 注意顺序:须在 stubLinkVars(内部置 shareDirectEnabled=true)之后再关掉,
	// 否则会被覆盖回 true。
	origSD := shareDirectEnabled
	shareDirectEnabled = func(d *QuarkUCShare) bool { return false }
	t.Cleanup(func() { shareDirectEnabled = origSD })
	d := &QuarkUCShare{Addition: Addition{ShareToken: "st"}, config: driver.Config{Name: "UCShare"}}
	file := &model.Object{ID: "fid-tok-pid", Name: "v.mp4"}

	link, err := d.Link(context.Background(), file, model.LinkArgs{})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if link.URL != "https://transfer.example/on" {
		t.Fatalf("免转存关闭时应走转存,got %s", link.URL)
	}
	if directCalls.Load() != 0 || resolveCalls.Load() != 1 {
		t.Fatalf("direct=%d resolve=%d, want 0/1", directCalls.Load(), resolveCalls.Load())
	}
}

// TestLink_MultiSourceAfterShareDirectFail 取链优先级:免转存 → 多账号分片 → 串行转存。
// 免转存失败后多账号取到链时,返回分片源(首源为 primary),不再走串行转存。
func TestLink_MultiSourceAfterShareDirectFail(t *testing.T) {
	directCalls, resolveCalls := stubLinkVars(t,
		func(d *QuarkUCShare, file model.Obj) (*model.Link, error) {
			return nil, errors.New("share direct fail")
		},
		func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) (*model.Link, error) {
			return &model.Link{URL: "https://transfer.example/x"}, nil
		})
	origMS, origCollect := multiSourceEnabled, collectMultiAccountLinks
	multiSourceEnabled = func(d *QuarkUCShare) bool { return true }
	collectMultiAccountLinks = func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) ([]*model.Link, bool) {
		return []*model.Link{
			{URL: "https://a.example/part"},
			{URL: "https://b.example/part"},
		}, true
	}
	t.Cleanup(func() {
		multiSourceEnabled = origMS
		collectMultiAccountLinks = origCollect
	})
	d := &QuarkUCShare{Addition: Addition{ShareToken: "st"}, config: driver.Config{Name: "UCShare"}}
	file := &model.Object{ID: "fid-tok-pid", Name: "v.mp4"}

	link, err := d.Link(context.Background(), file, model.LinkArgs{})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if link.URL != "https://a.example/part" {
		t.Fatalf("免转存失败后应返回多账号首源,got %s", link.URL)
	}
	if len(link.MultiSource) != 2 {
		t.Fatalf("应带回多账号分片源,got %d", len(link.MultiSource))
	}
	if directCalls.Load() != 1 || resolveCalls.Load() != 0 {
		t.Fatalf("direct=%d resolve=%d, want 1/0(免转存一次,多账号成功后不走串行)", directCalls.Load(), resolveCalls.Load())
	}
}

// TestLink_MultiSourceAllFailFallsToSerial 免转存与多账号全败时,串行转存兜底接住;
// 全链路对免转存只试顶层一次,不再回头重试。
func TestLink_MultiSourceAllFailFallsToSerial(t *testing.T) {
	directCalls, resolveCalls := stubLinkVars(t,
		func(d *QuarkUCShare, file model.Obj) (*model.Link, error) {
			return nil, errors.New("share direct fail")
		},
		func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) (*model.Link, error) {
			return &model.Link{URL: "https://transfer.example/serial"}, nil
		})
	origMS, origCollect := multiSourceEnabled, collectMultiAccountLinks
	multiSourceEnabled = func(d *QuarkUCShare) bool { return true }
	collectMultiAccountLinks = func(ctx context.Context, d *QuarkUCShare, file model.Obj, args model.LinkArgs) ([]*model.Link, bool) {
		return nil, true // 全部账号取链失败(如 UC 全员占位视频被拒),eligible 仍为 true
	}
	t.Cleanup(func() {
		multiSourceEnabled = origMS
		collectMultiAccountLinks = origCollect
	})
	d := &QuarkUCShare{Addition: Addition{ShareToken: "st"}, config: driver.Config{Name: "UCShare"}}
	file := &model.Object{ID: "fid-tok-pid", Name: "v.mp4"}

	link, err := d.Link(context.Background(), file, model.LinkArgs{})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if link.URL != "https://transfer.example/serial" {
		t.Fatalf("多账号全败后应由串行转存兜底,got %s", link.URL)
	}
	if directCalls.Load() != 1 {
		t.Fatalf("免转存只应试顶层一次,got %d", directCalls.Load())
	}
	if resolveCalls.Load() != 1 {
		t.Fatalf("expected serial resolve once, got %d", resolveCalls.Load())
	}
}
