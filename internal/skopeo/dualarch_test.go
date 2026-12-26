package skopeo

// dualarch_test 覆盖「AMD64+ARM64」模式:
//   - 纯函数:manifest 解析、目标引用拆分、凭证派生、架构取值校验;
//   - 基于 fake 替身的全流程:两平台合并、单平台/仅命中一平台的直通、无命中、
//     各步骤失败时的临时 tag 清理、取消、缺工具等分支。
//
// 不加 t.Parallel():SkopeoBin / ManifestToolBin 是全局配置,串行执行。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"images-repo-sync/internal/config"
	"images-repo-sync/internal/testutil"
)

const (
	dualSrc   = "docker.io/dualindex/img:1"
	dualDst   = "registry.example.com/mirror/img:1"
	amd64Temp = "registry.example.com/mirror/img:1-amd64-tmp"
	arm64Temp = "registry.example.com/mirror/img:1-arm64-tmp"
)

// callSummary 把一次替身调用概括成一行短文本,便于断言调用序列:
//
//	inspect [--raw] <ref> | copy [--all] <src> -> <dst> | push | delete <ref>
func callSummary(c testutil.FakeCall) string {
	sub := ""
	var refs []string
	hasAll, hasRaw := false, false
	for _, a := range c.Args {
		switch {
		case strings.HasPrefix(a, "docker://"):
			refs = append(refs, strings.TrimPrefix(a, "docker://"))
		case a == "--all":
			hasAll = true
		case a == "--raw":
			hasRaw = true
		case sub == "" && !strings.HasPrefix(a, "-"):
			sub = a
		}
	}
	switch sub {
	case "inspect":
		if hasRaw {
			return "inspect --raw " + strings.Join(refs, " ")
		}
		return "inspect " + strings.Join(refs, " ")
	case "copy":
		mode := "copy"
		if hasAll {
			mode = "copy --all"
		}
		return mode + " " + strings.Join(refs, " -> ")
	case "push":
		return "push"
	case "delete":
		return "delete " + strings.Join(refs, " ")
	}
	return strings.Join(c.Args, " ")
}

// summaries 把调用序列逐条转成短文本。
func summaries(calls []testutil.FakeCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, callSummary(c))
	}
	return out
}

// wantSummaries 断言调用序列与 want 完全一致,否则打印实际序列。
func wantSummaries(t *testing.T, calls []testutil.FakeCall, want []string) {
	t.Helper()
	got := summaries(calls)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("调用序列不一致:\n got  %q\n want %q", got, want)
	}
}

// hasArg 判断参数列表里是否有完全相等的项。
func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// TestParseSourceManifest 覆盖 manifest list 的各命中情况与单平台/非法输入。
func TestParseSourceManifest(t *testing.T) {
	idx := func(entries ...string) string {
		return `{"schemaVersion":2,"manifests":[` + strings.Join(entries, ",") + `]}`
	}
	e := func(osName, arch string) string {
		return `{"platform":{"os":"` + osName + `","architecture":"` + arch + `"}}`
	}
	const single = `{"schemaVersion":2,"config":{"digest":"sha256:abc"}}`

	cases := []struct {
		name     string
		raw      string
		isList   bool
		matched  []platform
		allPlats []platform
		wantErr  bool
	}{
		{"amd64+arm64 都在且混有其他平台",
			idx(e("linux", "amd64"), e("unknown", "unknown"), e("linux", "ppc64le"), e("linux", "arm64")),
			true,
			[]platform{{"linux", "amd64"}, {"linux", "arm64"}},
			[]platform{{"linux", "amd64"}, {"unknown", "unknown"}, {"linux", "ppc64le"}, {"linux", "arm64"}},
			false},
		{"只有 amd64(带证明清单)",
			idx(e("unknown", "unknown"), e("linux", "amd64")),
			true, []platform{{"linux", "amd64"}}, []platform{{"unknown", "unknown"}, {"linux", "amd64"}}, false},
		{"只有 arm64",
			idx(e("linux", "arm64"), e("linux", "s390x")),
			true, []platform{{"linux", "arm64"}}, []platform{{"linux", "arm64"}, {"linux", "s390x"}}, false},
		{"windows/amd64 不算数(仅 Linux)",
			idx(e("windows", "amd64"), e("linux", "s390x")),
			true, nil, []platform{{"windows", "amd64"}, {"linux", "s390x"}}, false},
		{"一个都不命中",
			idx(e("linux", "ppc64le"), e("linux", "s390x"), e("windows", "amd64")),
			true, nil, []platform{{"linux", "ppc64le"}, {"linux", "s390x"}, {"windows", "amd64"}}, false},
		{"重复平台去重",
			idx(e("linux", "amd64"), e("linux", "amd64")),
			true, []platform{{"linux", "amd64"}}, []platform{{"linux", "amd64"}}, false},
		{"缺 platform 的条目忽略",
			idx(`{"digest":"sha256:abc"}`, e("linux", "arm64")),
			true, []platform{{"linux", "arm64"}}, []platform{{"linux", "arm64"}}, false},
		{"单平台镜像不是 list", single, false, nil, nil, false},
		{"非法 JSON", `{not json`, false, nil, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info, err := parseSourceManifest(c.raw)
			if c.wantErr {
				if err == nil {
					t.Fatalf("期望报错,实际成功: %+v", info)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSourceManifest 失败: %v", err)
			}
			if info.isList != c.isList {
				t.Errorf("isList = %v, want %v", info.isList, c.isList)
			}
			if !reflect.DeepEqual(info.matched, c.matched) {
				t.Errorf("matched = %v, want %v", info.matched, c.matched)
			}
			if !reflect.DeepEqual(info.allPlats, c.allPlats) {
				t.Errorf("allPlats = %v, want %v", info.allPlats, c.allPlats)
			}
		})
	}
}

// TestSplitTagRef 覆盖常规引用、带端口、digest 引用、无 tag 与超长 tag。
func TestSplitTagRef(t *testing.T) {
	repo, tag, err := splitTagRef("harbor.example.com:5000/proj/ns/img:v1.25")
	if err != nil || repo != "harbor.example.com:5000/proj/ns/img" || tag != "v1.25" {
		t.Fatalf("got %q %q %v", repo, tag, err)
	}

	if _, _, err := splitTagRef("reg.example.com/proj/img@sha256:abc"); err == nil || !strings.Contains(err.Error(), "digest 引用") {
		t.Fatalf("digest 引用应报错, got %v", err)
	}
	if _, _, err := splitTagRef("reg.example.com/proj/img"); err == nil || !strings.Contains(err.Error(), "缺少 tag") {
		t.Fatalf("无 tag 应报错, got %v", err)
	}
	// 128 - len("-amd64-tmp") = 118 刚好可用,119 超长。
	okTag := strings.Repeat("a", maxTagLen-len("-amd64-tmp"))
	if _, tag, err := splitTagRef("reg.example.com/img:" + okTag); err != nil || tag != okTag {
		t.Fatalf("边界长度 tag 应可用, got %q %v", tag, err)
	}
	if _, _, err := splitTagRef("reg.example.com/img:" + okTag + "a"); err == nil || !strings.Contains(err.Error(), "过长") {
		t.Fatalf("超长 tag 应报错, got %v", err)
	}
}

func TestRegistryHostname(t *testing.T) {
	cases := []struct{ ref, want string }{
		{"Harbor.Example.com:7000/ns/img", "harbor.example.com:7000"},
		{"http://192.168.0.15/ns/img", "192.168.0.15"},
		{"https://reg.example.com/img:1", "reg.example.com"},
		{"localhost:5000/a/b", "localhost:5000"},
		{"reg.example.com/proj/ns/img:v1", "reg.example.com"},
	}
	for _, c := range cases {
		if got := registryHostname(c.ref); got != c.want {
			t.Errorf("registryHostname(%q) = %q, want %q", c.ref, got, c.want)
		}
	}
}

// TestWriteManifestToolConfig 验证凭证按键(可带 scheme,忽略大小写)匹配,并改写成裸主机名的键。
func TestWriteManifestToolConfig(t *testing.T) {
	authPath := filepath.Join(t.TempDir(), "auth.json")
	src := `{"auths":{"http://Reg.Example.com":{"auth":"dXNlcjpwYXNz"},"other.example.com":{"auth":"eHh4"}}}`
	if err := os.WriteFile(authPath, []byte(src), 0o600); err != nil {
		t.Fatalf("写 auth 文件失败: %v", err)
	}

	// 命中:键改写为裸主机名(小写),其他仓库的凭证不带入。
	cfg, err := writeManifestToolConfig(authPath, "reg.example.com")
	if err != nil || cfg == "" {
		t.Fatalf("应派生出凭证文件, got %q %v", cfg, err)
	}
	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("读取派生凭证失败: %v", err)
	}
	var got authFile
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("解析派生凭证失败: %v", err)
	}
	want := authFile{Auths: map[string]authEntry{"reg.example.com": {Auth: "dXNlcjpwYXNz"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("派生凭证 = %+v, want %+v", got, want)
	}

	// 没有匹配项:返回空串(匿名访问,不传 --docker-cfg)。
	if cfg, err := writeManifestToolConfig(authPath, "none.example.com"); err != nil || cfg != "" {
		t.Errorf("无匹配应返回空串, got %q %v", cfg, err)
	}

	// 源文件不存在:报错而非静默匿名。
	if _, err := writeManifestToolConfig(filepath.Join(t.TempDir(), "missing.json"), "reg.example.com"); err == nil {
		t.Error("凭证文件不存在应报错")
	}
}

// TestArchValues 锁定架构取值集合与帮助文案。
func TestArchValues(t *testing.T) {
	for _, a := range ArchOptions {
		if !ValidArch(a) {
			t.Errorf("ValidArch(%q) = false", a)
		}
	}
	for _, bad := range []string{"", "i386", "amd64+arm64", "AMD64"} {
		if ValidArch(bad) {
			t.Errorf("ValidArch(%q) = true", bad)
		}
	}
	if got := ArchHelp(); got != "amd64 / arm64 / amd64arm64 / all" {
		t.Errorf("ArchHelp() = %q", got)
	}
	// 取值长度受 sync_tasks.arch varchar(10) 限制(SQLite 虽不强制,但声明要自洽)。
	if len(ArchAMD64ARM64) > 10 {
		t.Errorf("ArchAMD64ARM64 长度 %d 超过 varchar(10)", len(ArchAMD64ARM64))
	}
}

// TestCopyDualArchBothPlatforms 两平台都在:逐架构复制到临时 tag → manifest-tool 合并,
// 且各步骤的 flag(凭证、insecure、明文 HTTP、digest 保留)按预期传递。
// 成功后临时 tag 必须保留、不得删除:多数仓库「按 tag 删除」会连 manifest 一起删掉,
// 而 manifest list 的子镜像正是靠这两个 tag 保持被引用(端到端实测踩过)。
func TestCopyDualArchBothPlatforms(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)

	authPath := filepath.Join(t.TempDir(), "dst-auth.json")
	if err := os.WriteFile(authPath, []byte(`{"auths":{"http://registry.example.com":{"auth":"dXNlcjpwYXNz"}}}`), 0o600); err != nil {
		t.Fatalf("写 auth 文件失败: %v", err)
	}
	var lines []string
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := Copy(ctx, CopyOptions{
		SrcRef: dualSrc, SrcInsecure: true,
		DstRef: dualDst, DstAuthFile: authPath, DstInsecure: true, DstPlainHTTP: true,
		PreserveDigests: true, Arch: ArchAMD64ARM64,
	}, func(line string) { lines = append(lines, line) })
	if !res.OK {
		t.Fatalf("copy 应成功: %+v", res)
	}

	calls := testutil.ReadFakeCalls(t, log)
	wantSummaries(t, calls, []string{
		"inspect --raw " + dualSrc,
		"copy " + dualSrc + " -> " + amd64Temp,
		"copy " + dualSrc + " -> " + arm64Temp,
		"push",
	})
	kept := ""
	for _, l := range lines {
		if strings.HasPrefix(l, "已保留临时 tag ") {
			kept = l
		}
	}
	if !strings.Contains(kept, amd64Temp) || !strings.Contains(kept, arm64Temp) {
		t.Errorf("应在日志中说明保留了哪些临时 tag,实际: %q;全部日志: %q", kept, lines)
	}

	// 逐架构 copy:amd64 用 --override-arch,带齐 digest 保留/凭证/insecure flag(顺序即 buildCopyArgs)。
	wantCopy := []string{
		"--override-arch=amd64", "--override-os=linux", "copy", "--preserve-digests",
		"--dest-authfile=" + authPath, "--src-tls-verify=false", "--dest-tls-verify=false",
		"docker://" + dualSrc, "docker://" + amd64Temp,
	}
	if !reflect.DeepEqual(calls[1].Args, wantCopy) {
		t.Errorf("amd64 copy 参数:\n got  %v\n want %v", calls[1].Args, wantCopy)
	}
	if got := calls[2].Args[0]; got != "--override-arch=arm64" {
		t.Errorf("arm64 copy 的全局 flag = %q", got)
	}

	// manifest-tool:insecure + 明文 HTTP + 派生凭证(--docker-cfg 的键为裸主机名)。
	pushArgs := calls[3].Args
	n := len(pushArgs)
	if n < 3 || pushArgs[n-3] != "push" || pushArgs[n-2] != "from-spec" {
		t.Fatalf("push 子命令错误: %v", pushArgs)
	}
	for _, flag := range []string{"--insecure", "--plain-http"} {
		if !hasArg(pushArgs, flag) {
			t.Errorf("manifest-tool 缺少 %s: %v", flag, pushArgs)
		}
	}
	cfgPath := ""
	for _, a := range pushArgs {
		if strings.HasPrefix(a, "--docker-cfg=") {
			cfgPath = strings.TrimPrefix(a, "--docker-cfg=")
		}
	}
	// 派生凭证的临时文件在 Copy 返回前已删除,内容由替身在调用时刻留档:键为裸主机名(不带 scheme)。
	if calls[3].Cfg == "" {
		t.Fatal("manifest-tool 未带有效的 --docker-cfg")
	}
	if !strings.Contains(calls[3].Cfg, `"registry.example.com"`) || strings.Contains(calls[3].Cfg, "http://") {
		t.Errorf("派生凭证应按裸主机名建键: %s", calls[3].Cfg)
	}

	// spec 以目标引用为准,两个平台各指向自己的临时 tag。
	var spec manifestSpec
	if err := yaml.Unmarshal([]byte(calls[3].Spec), &spec); err != nil {
		t.Fatalf("解析 spec 失败: %v", err)
	}
	wantSpec := manifestSpec{
		Image: dualDst,
		Manifests: []manifestSpecEntry{
			{Image: amd64Temp, Platform: platform{"linux", "amd64"}},
			{Image: arm64Temp, Platform: platform{"linux", "arm64"}},
		},
	}
	if !reflect.DeepEqual(spec, wantSpec) {
		t.Errorf("spec = %+v, want %+v", spec, wantSpec)
	}

	// 临时文件均已清理:spec 与派生凭证。
	if _, err := os.Stat(pushArgs[n-1]); !os.IsNotExist(err) {
		t.Errorf("spec 临时文件未删除: %v", err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Errorf("派生凭证临时文件未删除: %v", err)
	}
}

// TestCopyDualArchSinglePlatformImage 源是单平台镜像:等价于「所有架构」,不产生临时 tag。
func TestCopyDualArchSinglePlatformImage(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := Copy(ctx, CopyOptions{SrcRef: "docker.io/library/single/img:1", DstRef: dualDst, Arch: ArchAMD64ARM64}, nil)
	if !res.OK {
		t.Fatalf("copy 应成功: %+v", res)
	}
	wantSummaries(t, testutil.ReadFakeCalls(t, log), []string{
		"inspect --raw docker.io/library/single/img:1",
		"copy --all docker.io/library/single/img:1 -> " + dualDst,
	})
}

// TestCopyDualArchOnePlatformHit 源 list 只命中一个白名单平台:直接按该架构复制到目标,不合并。
func TestCopyDualArchOnePlatformHit(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for i, c := range []struct{ src, arch string }{
		{"docker.io/amd64index/img:1", "amd64"},
		{"docker.io/arm64index/img:1", "arm64"},
	} {
		res := Copy(ctx, CopyOptions{SrcRef: c.src, DstRef: dualDst, Arch: ArchAMD64ARM64}, nil)
		if !res.OK {
			t.Fatalf("%s: copy 应成功: %+v", c.src, res)
		}
		calls := testutil.ReadFakeCalls(t, log)
		wantSummaries(t, calls[i*2:], []string{
			"inspect --raw " + c.src,
			"copy " + c.src + " -> " + dualDst,
		})
		if got := calls[i*2+1].Args[0]; got != "--override-arch="+c.arch {
			t.Errorf("%s: 架构 flag = %q", c.src, got)
		}
	}
}

// TestCopyDualArchNoMatchingPlatform 源 list 里两个白名单平台都没有:报可读错误,不做任何复制。
func TestCopyDualArchNoMatchingPlatform(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := Copy(ctx, CopyOptions{SrcRef: "docker.io/otherindex/img:1", DstRef: dualDst, Arch: ArchAMD64ARM64}, nil)
	if res.OK {
		t.Fatal("无命中平台应失败")
	}
	for _, want := range []string{"不包含 linux/amd64 与 linux/arm64", "linux/ppc64le", "linux/s390x", "windows/amd64"} {
		if !strings.Contains(res.StderrTail, want) {
			t.Errorf("错误信息应包含 %q,实际: %q", want, res.StderrTail)
		}
	}
	wantSummaries(t, testutil.ReadFakeCalls(t, log), []string{"inspect --raw docker.io/otherindex/img:1"})
}

// TestCopyDualArchInspectFailures 读源 manifest 的三种失败:命令失败、输出非法 JSON、长报错不被截断。
func TestCopyDualArchInspectFailures(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cases := map[string]string{
		"docker.io/failraw/img:1": "读取源镜像 manifest 失败",
		"docker.io/badraw/img:1":  "解析源镜像 manifest 失败",
		// 这一步的报错用户只能看到这一句:约 400 字符的 stderr,末尾的根因标记不能被默认的 200 字节截断切掉。
		"docker.io/longerr/img:1": "ROOT_CAUSE=EOF",
	}
	for src, want := range cases {
		res := Copy(ctx, CopyOptions{SrcRef: src, DstRef: dualDst, Arch: ArchAMD64ARM64}, nil)
		if res.OK || !strings.Contains(res.StderrTail, want) {
			t.Errorf("%s: got ok=%v tail=%q, 期望包含 %q", src, res.OK, res.StderrTail, want)
		}
	}
}

// TestCopyDualArchCopyFailureCleansTempTag 某个架构复制失败:清理已推送的临时 tag,不再继续。
func TestCopyDualArchCopyFailureCleansTempTag(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)
	const src = "docker.io/dualindex/failcopy/img:1"

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := Copy(ctx, CopyOptions{SrcRef: src, DstRef: dualDst, Arch: ArchAMD64ARM64}, nil)
	if res.OK {
		t.Fatal("复制失败应返回失败")
	}
	for _, want := range []string{"复制 linux/amd64 失败", "unauthorized"} {
		if !strings.Contains(res.StderrTail, want) {
			t.Errorf("错误信息应包含 %q,实际: %q", want, res.StderrTail)
		}
	}
	wantSummaries(t, testutil.ReadFakeCalls(t, log), []string{
		"inspect --raw " + src,
		"copy " + src + " -> " + amd64Temp,
		"delete " + amd64Temp,
	})
}

// TestCopyDualArchMergeFailureCleansTempTags 合并失败:两个临时 tag 都清理(复用目标的 skopeo
// auth.json 与 insecure 设置),并带上 manifest-tool 的报错。
func TestCopyDualArchMergeFailureCleansTempTags(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)
	const dst = "registry.example.com/mirror/failmerge/img:1"
	authPath := filepath.Join(t.TempDir(), "dst-auth.json")
	if err := os.WriteFile(authPath, []byte(`{"auths":{"registry.example.com":{"auth":"dXNlcjpwYXNz"}}}`), 0o600); err != nil {
		t.Fatalf("写 auth 文件失败: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := Copy(ctx, CopyOptions{SrcRef: dualSrc, DstRef: dst, DstAuthFile: authPath, DstInsecure: true, Arch: ArchAMD64ARM64}, nil)
	if res.OK {
		t.Fatal("合并失败应返回失败")
	}
	for _, want := range []string{"合并 manifest list 失败", "authentication required"} {
		if !strings.Contains(res.StderrTail, want) {
			t.Errorf("错误信息应包含 %q,实际: %q", want, res.StderrTail)
		}
	}
	calls := testutil.ReadFakeCalls(t, log)
	wantSummaries(t, calls, []string{
		"inspect --raw " + dualSrc,
		"copy " + dualSrc + " -> " + dst + "-amd64-tmp",
		"copy " + dualSrc + " -> " + dst + "-arm64-tmp",
		"push",
		"delete " + dst + "-amd64-tmp",
		"delete " + dst + "-arm64-tmp",
	})
	wantDelete := []string{"delete", "--authfile=" + authPath, "--tls-verify=false", "docker://" + dst + "-amd64-tmp"}
	if !reflect.DeepEqual(calls[4].Args, wantDelete) {
		t.Errorf("delete 参数 = %v, want %v", calls[4].Args, wantDelete)
	}
}

// TestCopyDualArchCleanupFailureKeepsOriginalError 失败路径上的清理是尽力而为:
// 仓库不支持删除(faildelete)时逐个告警;临时 tag 本就不存在(missingtag)时视为已清理、不告警。
// 两种情况都保留原始的合并失败信息。
func TestCopyDualArchCleanupFailureKeepsOriginalError(t *testing.T) {
	testutil.UseFakeSkopeo(t)

	run := func(repo string) (CopyResult, int) {
		var lines []string
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res := Copy(ctx, CopyOptions{SrcRef: dualSrc, DstRef: repo + "/img:1", Arch: ArchAMD64ARM64}, func(line string) {
			lines = append(lines, line)
		})
		warns := 0
		for _, l := range lines {
			if strings.HasPrefix(l, "警告: 删除临时 tag ") {
				warns++
			}
		}
		return res, warns
	}

	// 仓库不支持删除:两个临时 tag 各告警一次,返回的仍是原始的合并失败信息。
	if res, warns := run("registry.example.com/mirror/failmerge/faildelete"); res.OK || warns != 2 ||
		!strings.Contains(res.StderrTail, "合并 manifest list 失败") {
		t.Errorf("删除失败应告警 2 次并保留原始错误: ok=%v warns=%d tail=%q", res.OK, warns, res.StderrTail)
	}
	// 临时 tag 本就不存在:视为已清理,不告警。
	if res, warns := run("registry.example.com/mirror/failmerge/missingtag"); res.OK || warns != 0 ||
		!strings.Contains(res.StderrTail, "合并 manifest list 失败") {
		t.Errorf("tag 不存在不应告警: ok=%v warns=%d tail=%q", res.OK, warns, res.StderrTail)
	}
}

func TestIsManifestNotFound(t *testing.T) {
	for _, in := range []string{
		`level=fatal msg="attempting delete endpoint: manifest unknown"`,
		`time="..." level=fatal msg="registry returned 404"`,
		`Error: manifest not found`,
		`level=fatal msg="deleting manifest: NAME_UNKNOWN"`, // 仓库都没建起来(复制在推送前就失败)
	} {
		if !isManifestNotFound(in) {
			t.Errorf("isManifestNotFound(%q) = false", in)
		}
	}
	for _, in := range []string{
		`unsupported: deleting tags is disabled`,
		`unauthorized: authentication required`,
		``,
	} {
		if isManifestNotFound(in) {
			t.Errorf("isManifestNotFound(%q) = true", in)
		}
	}
}

// TestCopyDualArchMissingManifestTool 缺 manifest-tool:在复制前就报错,不白复制一轮。
func TestCopyDualArchMissingManifestTool(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)
	saved := config.AppConfig.ManifestToolBin
	config.AppConfig.ManifestToolBin = "definitely-not-exist-manifest-tool"
	t.Cleanup(func() { config.AppConfig.ManifestToolBin = saved })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := Copy(ctx, CopyOptions{SrcRef: dualSrc, DstRef: dualDst, Arch: ArchAMD64ARM64}, nil)
	if res.OK || !strings.Contains(res.StderrTail, "未找到 manifest-tool") {
		t.Fatalf("缺 manifest-tool 应报可读错误: %+v", res)
	}
	wantSummaries(t, testutil.ReadFakeCalls(t, log), []string{"inspect --raw " + dualSrc})
}

// TestCopyDualArchDigestTarget 目标是 digest 引用:无法派生临时 tag,在复制前报错。
func TestCopyDualArchDigestTarget(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := Copy(ctx, CopyOptions{SrcRef: dualSrc, DstRef: "registry.example.com/mirror/img@sha256:abc", Arch: ArchAMD64ARM64}, nil)
	if res.OK || !strings.Contains(res.StderrTail, "digest 引用") {
		t.Fatalf("digest 目标应报错: %+v", res)
	}
	wantSummaries(t, testutil.ReadFakeCalls(t, log), []string{"inspect --raw " + dualSrc})
}

// TestCopyDualArchCanceled 复制过程中任务被取消:及时返回失败,且不再执行清理命令
// (ctx 已取消,下次同步同一镜像会覆盖并清理同名临时 tag)。
func TestCopyDualArchCanceled(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)
	const src = "docker.io/slowcopy/dualindex/img:1"

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(800 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res := Copy(ctx, CopyOptions{SrcRef: src, DstRef: dualDst, Arch: ArchAMD64ARM64}, nil)
	elapsed := time.Since(start)
	if res.OK {
		t.Fatal("取消后应返回失败")
	}
	if elapsed >= 20*time.Second {
		t.Fatalf("取消后仍阻塞 %v", elapsed)
	}
	wantSummaries(t, testutil.ReadFakeCalls(t, log), []string{
		"inspect --raw " + src,
		"copy " + src + " -> " + amd64Temp,
	})
}

// TestManifestToolVersionWithFake 启动期自检能取到版本行;二进制缺失返回空串。
func TestManifestToolVersionWithFake(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if v := ManifestToolVersion(ctx); v == "" {
		t.Fatal("ManifestToolVersion 应返回版本行")
	}

	saved := config.AppConfig.ManifestToolBin
	config.AppConfig.ManifestToolBin = "definitely-not-exist-manifest-tool"
	t.Cleanup(func() { config.AppConfig.ManifestToolBin = saved })
	if v := ManifestToolVersion(ctx); v != "" {
		t.Fatalf("二进制不存在应返回空串, got %q", v)
	}
}
