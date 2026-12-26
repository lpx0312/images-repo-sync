package task

// dual_arch_test 覆盖任务架构为 amd64arm64 时的 runner 行为:走多步编排(逐架构复制 →
// manifest-tool 合并),成功后回填目标 digest 且保留临时 tag;明文 HTTP 目标把 --plain-http 传给
// manifest-tool(skopeo 自身会回退到 HTTP,manifest-tool 不会)。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"images-repo-sync/internal/model"
	"images-repo-sync/internal/skopeo"
	"images-repo-sync/internal/testutil"
)

func TestRunTaskDualArch(t *testing.T) {
	db := testutil.NewTestDB(t)
	testutil.UseFakeSkopeo(t)
	log := testutil.StartFakeCallLog(t)

	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()
	src := seedRegistry(t, db, "dual-src", probeSrv.URL)
	// 目标配置带 http:// 前缀(明文 registry)并跳过 TLS。
	dst := seedRegistry(t, db, "dual-dst", "http://dst.example.com")
	if err := db.Model(&model.Registry{}).Where("id = ?", dst.ID).Update("insecure", true).Error; err != nil {
		t.Fatalf("更新目标仓库失败: %v", err)
	}

	const (
		srcRef = "src.example.com/dualindex/app:v1"
		dstRef = "dst.example.com/proj/app:v1"
	)
	task, _ := seedTask(t, db, model.SyncTask{
		Status: model.TaskStatusPending, Mode: model.ModeFlat, Arch: skopeo.ArchAMD64ARM64,
		SourceRegistryID: src.ID, TargetRegistryID: dst.ID,
	}, 0)
	item := model.SyncTaskItem{
		TaskID: task.ID, SourceRegistryID: src.ID, TargetRegistryID: dst.ID,
		SourceRef: srcRef, TargetRef: dstRef, Status: model.ItemStatusPending,
	}
	if err := db.Create(&item).Error; err != nil {
		t.Fatalf("seed 明细失败: %v", err)
	}

	if err := Instance().runTask(task.ID); err != nil {
		t.Fatalf("runTask 失败: %v", err)
	}

	tk := reloadTask(t, db, task.ID)
	if tk.Status != model.TaskStatusSuccess || tk.Succeeded != 1 || tk.Failed != 0 {
		t.Errorf("任务终态 = %s(succeeded=%d failed=%d), want success/1/0;err=%q", tk.Status, tk.Succeeded, tk.Failed, tk.Error)
	}
	var got model.SyncTaskItem
	if err := db.First(&got, item.ID).Error; err != nil {
		t.Fatalf("加载明细失败: %v", err)
	}
	// 成功后由 InspectDigest 回填目标 manifest list 的 digest(替身返回固定值 sha256:faaa…)。
	if got.Status != model.ItemStatusSuccess || !strings.HasPrefix(got.Digest, "sha256:faaaaa") {
		t.Errorf("明细 = %s digest=%q, want success + sha256:faaa…;err=%q", got.Status, got.Digest, got.Error)
	}

	// 调用序列:合并步骤带了明文 HTTP 与 insecure;成功后不删除临时 tag(删除会连带删掉子镜像,
	// 损坏 manifest list),日志说明保留了哪些临时 tag。
	calls := testutil.ReadFakeCalls(t, log)
	var pushes, deletes, copies int
	for _, c := range calls {
		joined := strings.Join(c.Args, " ")
		switch {
		case strings.Contains(joined, " push from-spec "):
			pushes++
			for _, flag := range []string{"--plain-http", "--insecure"} {
				if !strings.Contains(" "+joined+" ", " "+flag+" ") {
					t.Errorf("manifest-tool 缺少 %s: %v", flag, c.Args)
				}
			}
			if !strings.Contains(c.Cfg, `"dst.example.com"`) {
				t.Errorf("派生凭证应按裸主机名建键: %s", c.Cfg)
			}
		case strings.HasPrefix(joined, "delete "):
			deletes++
		case strings.Contains(joined, " copy "):
			copies++
		}
	}
	if copies != 2 || pushes != 1 || deletes != 0 {
		t.Errorf("调用次数 = copy %d / push %d / delete %d, want 2 / 1 / 0;全部调用: %+v", copies, pushes, deletes, calls)
	}
}
