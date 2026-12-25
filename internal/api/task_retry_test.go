package api

// 任务手动重试(POST /api/tasks/:id/retry)的接口级测试:
// 状态校验、只重置未成功明细、已成功明细不重跑、仓库被删提前拒绝、无可重试明细拒绝。

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"images-repo-sync/internal/model"
	"images-repo-sync/internal/task"
	"images-repo-sync/internal/testutil"
)

// seedFinishedTask 落库一个终态任务并按给定状态批量建明细(匿名 docker.io 源,无需 probe),
// 返回任务与明细。
func seedFinishedTask(t *testing.T, db *gorm.DB, status string, targetID uint, itemStatuses []string) (model.SyncTask, []model.SyncTaskItem) {
	t.Helper()
	past := time.Now().Add(-2 * time.Hour)
	counts := map[string]int{}
	for _, s := range itemStatuses {
		counts[s]++
	}
	tk := model.SyncTask{
		Status: status, Mode: "flat", TargetRegistryID: targetID,
		Total: len(itemStatuses), Succeeded: counts[model.ItemStatusSuccess],
		Failed: counts[model.ItemStatusFailed], Skipped: counts[model.ItemStatusSkipped],
		Error: "上一轮错误", StartedAt: &past, FinishedAt: &past,
	}
	if err := db.Create(&tk).Error; err != nil {
		t.Fatalf("seed task 失败: %v", err)
	}
	items := make([]model.SyncTaskItem, 0, len(itemStatuses))
	for i, s := range itemStatuses {
		it := model.SyncTaskItem{
			TaskID: tk.ID, SourceHost: "docker.io",
			SourceRef: "docker.io/library/nginx:" + jsonInt(int64(i)),
			TargetRef: "dst.example.com/proj/nginx:" + jsonInt(int64(i)),
			Status:    s, StartedAt: &past, FinishedAt: &past,
		}
		switch s {
		case model.ItemStatusSuccess:
			it.Digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		case model.ItemStatusFailed:
			it.Error = "上一轮失败原因"
		}
		items = append(items, it)
	}
	if len(items) > 0 {
		if err := db.Create(&items).Error; err != nil {
			t.Fatalf("seed items 失败: %v", err)
		}
	}
	return tk, items
}

// retryResponse 是 retry 接口响应的本地镜像。
type retryResponse struct {
	Message string `json:"message"`
	Task    taskVO `json:"task"`
}

func TestTaskRetryValidation(t *testing.T) {
	r, db, token := newAuthed(t)
	dst := createRegistryViaAPI(t, r, token, "rv-dst", "dst.example.com", "generic")

	// 不存在 → 404。
	if w := do(r, token, http.MethodPost, "/api/tasks/999/retry", nil); w.Code != http.StatusNotFound {
		t.Errorf("不存在的任务应 404: %d %s", w.Code, w.Body.String())
	}

	// 非失败/取消状态 → 400,且任务不被改写。
	for _, status := range []string{model.TaskStatusPending, model.TaskStatusRunning, model.TaskStatusSuccess} {
		tk, _ := seedFinishedTask(t, db, status, dst, []string{model.ItemStatusSuccess})
		w := do(r, token, http.MethodPost, "/api/tasks/"+itoa(tk.ID)+"/retry", nil)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "只有失败或已取消") {
			t.Errorf("状态 %s 应拒绝重试: %d %s", status, w.Code, w.Body.String())
		}
		var after model.SyncTask
		db.First(&after, tk.ID)
		if after.Status != status || after.RetryCount != 0 {
			t.Errorf("状态 %s 被拒后不应改写: status=%s retry_count=%d", status, after.Status, after.RetryCount)
		}
	}
}

// TestTaskRetryFailedTask 失败任务重试:failed/skipped 明细重置并重新执行,
// 已 success 的明细保持不动(digest/finished_at 不变),计数按全量回填,retry_count+1。
func TestTaskRetryFailedTask(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	r, db, token := newAuthed(t)
	_ = task.Instance()
	dst := createRegistryViaAPI(t, r, token, "rt-dst", "dst.example.com", "generic")

	tk, items := seedFinishedTask(t, db, model.TaskStatusFailed, dst, []string{
		model.ItemStatusSuccess, model.ItemStatusFailed, model.ItemStatusSkipped,
	})

	w := do(r, token, http.MethodPost, "/api/tasks/"+itoa(tk.ID)+"/retry", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("重试应 200: %d %s", w.Code, w.Body.String())
	}
	var resp retryResponse
	decode(t, w, &resp)
	if !strings.Contains(resp.Message, "重试 2 条") {
		t.Errorf("message = %q, want 含 \"重试 2 条\"", resp.Message)
	}
	if resp.Task.Status != model.TaskStatusPending && resp.Task.Status != model.TaskStatusRunning {
		t.Errorf("响应任务状态 = %s, want pending/running", resp.Task.Status)
	}

	testutil.WaitFor(t, 15*time.Second, "重试任务执行完成", func() bool {
		var x model.SyncTask
		db.First(&x, tk.ID)
		return x.Status == model.TaskStatusSuccess || x.Status == model.TaskStatusFailed
	})

	var after model.SyncTask
	db.First(&after, tk.ID)
	if after.Status != model.TaskStatusSuccess {
		t.Fatalf("重试后任务状态 = %s(err=%s), want success", after.Status, after.Error)
	}
	if after.RetryCount != 1 {
		t.Errorf("retry_count = %d, want 1", after.RetryCount)
	}
	if after.Total != 3 || after.Succeeded != 3 || after.Failed != 0 || after.Skipped != 0 {
		t.Errorf("计数 = total %d / succeeded %d / failed %d / skipped %d, want 3/3/0/0",
			after.Total, after.Succeeded, after.Failed, after.Skipped)
	}
	if after.Error != "" {
		t.Errorf("任务级 error 未清空: %q", after.Error)
	}
	// 已成功的明细不被重跑:digest 与 finished_at 保持 seed 值。
	var kept model.SyncTaskItem
	db.First(&kept, items[0].ID)
	if kept.Digest != items[0].Digest || kept.FinishedAt == nil || !kept.FinishedAt.Equal(*items[0].FinishedAt) {
		t.Errorf("已成功明细被重跑: digest=%s finished_at=%v", kept.Digest, kept.FinishedAt)
	}
	// 其余明细重新执行成功且 error 清空。
	for _, id := range []uint{items[1].ID, items[2].ID} {
		var it model.SyncTaskItem
		db.First(&it, id)
		if it.Status != model.ItemStatusSuccess || it.Error != "" || it.Digest == "" {
			t.Errorf("明细 %d = %s err=%q digest=%q, want success 且无 error 有 digest", id, it.Status, it.Error, it.Digest)
		}
	}

	// 成功后再次重试 → 拒绝。
	w = do(r, token, http.MethodPost, "/api/tasks/"+itoa(tk.ID)+"/retry", nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("成功任务重试应 400: %d %s", w.Code, w.Body.String())
	}
}

// TestTaskRetryCanceledTask 排队中被取消的任务(明细仍为 pending)也可重试。
func TestTaskRetryCanceledTask(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	r, db, token := newAuthed(t)
	_ = task.Instance()
	dst := createRegistryViaAPI(t, r, token, "rc-dst", "dst.example.com", "generic")

	tk, _ := seedFinishedTask(t, db, model.TaskStatusCanceled, dst, []string{model.ItemStatusPending, model.ItemStatusPending})

	w := do(r, token, http.MethodPost, "/api/tasks/"+itoa(tk.ID)+"/retry", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("取消任务重试应 200: %d %s", w.Code, w.Body.String())
	}
	var resp retryResponse
	decode(t, w, &resp)
	if !strings.Contains(resp.Message, "重试 2 条") {
		t.Errorf("message = %q", resp.Message)
	}
	testutil.WaitFor(t, 15*time.Second, "取消任务重试完成", func() bool {
		var x model.SyncTask
		db.First(&x, tk.ID)
		return x.Status == model.TaskStatusSuccess || x.Status == model.TaskStatusFailed
	})
	var after model.SyncTask
	db.First(&after, tk.ID)
	if after.Status != model.TaskStatusSuccess || after.Succeeded != 2 || after.RetryCount != 1 {
		t.Errorf("重试后 = %s succeeded=%d retry_count=%d, want success/2/1", after.Status, after.Succeeded, after.RetryCount)
	}
}

// TestTaskRetryRegistryDeleted 任务涉及的仓库已被删除:入队前即拒绝,任务保持原终态。
func TestTaskRetryRegistryDeleted(t *testing.T) {
	r, db, token := newAuthed(t)
	tk, _ := seedFinishedTask(t, db, model.TaskStatusFailed, 999, []string{model.ItemStatusFailed})

	w := do(r, token, http.MethodPost, "/api/tasks/"+itoa(tk.ID)+"/retry", nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "已被删除") {
		t.Fatalf("仓库被删应 400: %d %s", w.Code, w.Body.String())
	}
	var after model.SyncTask
	db.First(&after, tk.ID)
	if after.Status != model.TaskStatusFailed || after.RetryCount != 0 {
		t.Errorf("拒绝后任务被改写: status=%s retry_count=%d", after.Status, after.RetryCount)
	}
	var item model.SyncTaskItem
	db.Where("task_id = ?", tk.ID).First(&item)
	if item.Status != model.ItemStatusFailed {
		t.Errorf("拒绝后明细被改写: %s", item.Status)
	}
}

// TestTaskRetryNothingToRetry 终态但明细全部成功(如全部跑完后才被取消):没有可重试的明细。
func TestTaskRetryNothingToRetry(t *testing.T) {
	r, db, token := newAuthed(t)
	dst := createRegistryViaAPI(t, r, token, "rn-dst", "dst.example.com", "generic")
	tk, _ := seedFinishedTask(t, db, model.TaskStatusCanceled, dst, []string{model.ItemStatusSuccess})

	w := do(r, token, http.MethodPost, "/api/tasks/"+itoa(tk.ID)+"/retry", nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "没有需要重试") {
		t.Fatalf("无可重试明细应 400: %d %s", w.Code, w.Body.String())
	}
}
