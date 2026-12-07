package models

import "testing"

// 金标准：下面的值是加上游模式之前（PR 45 的 base）UpstreamFingerprint 实际输出的字节。
// 自填（custom）模式下指纹算法一个字节都不能变：在途任务提交时落库了指纹，重启续轮询时拿它和当前凭据比，
// 算法一变，所有在途任务都会被判成「上游已变更」。
var goldenFingerprints = []struct{ base, key, want string }{
	{"https://a.example", "sk-a", "https://a.example#a4a6d307ad00fa67"},
	{"https://a.example/v1/", " sk-a ", "https://a.example#a4a6d307ad00fa67"},
	{"https://a.example/v1", "sk-secret-1234", "https://a.example#5097aef7ec4ea92d"},
	{"http://127.0.0.1:3000/", "sk-fake-golden-0001", "http://127.0.0.1:3000#b3eee62bc64537f1"},
	{"", "", "#e3b0c44298fc1c14"},
}

func TestUpstreamFingerprintGolden(t *testing.T) {
	for _, g := range goldenFingerprints {
		if got := UpstreamFingerprint(g.base, g.key); got != g.want {
			t.Errorf("UpstreamFingerprint(%q, %q) = %q, 金标准 %q", g.base, g.key, got, g.want)
		}
	}
}
