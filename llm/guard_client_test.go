package llm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"
)

type MockInternalClient struct {
	Response *ChatResponse
	Err      error
	Calls    int
	OnCall   func() // 呼ばれたときに走らせる処理。呼び出しの途中で呼び出し元の ctx が切れる場面を作るのに使う
}

func (m *MockInternalClient) CreateChatCompletionWithTokens(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	m.Calls++
	if m.OnCall != nil {
		m.OnCall()
	}
	return m.Response, m.Err
}

func (m *MockInternalClient) ModelName() string {
	return "mock-model"
}

type MockRepository struct {
	Config     *LLMFunctionConfig
	ConfigErr  error
	Count      int
	CountErr   error
	SavedLogs  []*LLMLog
	SavedCtxs  []savedCtx // SaveLog に渡された ctx の、保存した時点の状態
	SaveLogErr error
	UpdateErr  error
}

func (m *MockRepository) GetConfig(ctx context.Context, feature string) (*LLMFunctionConfig, error) {
	return m.Config, m.ConfigErr
}

func (m *MockRepository) GetDailyUsageCount(ctx context.Context, feature string) (int, error) {
	return m.Count, m.CountErr
}

func (m *MockRepository) SaveLog(ctx context.Context, log *LLMLog) (int64, error) {
	m.SavedLogs = append(m.SavedLogs, log)
	deadline, hasDeadline := ctx.Deadline()
	m.SavedCtxs = append(m.SavedCtxs, savedCtx{err: ctx.Err(), deadline: deadline, hasDeadline: hasDeadline})
	return 1, m.SaveLogErr
}

func (m *MockRepository) UpdateLogValidation(ctx context.Context, logID int64, appStatus AppStatus, appError string) error {
	return m.UpdateErr
}

// savedCtx は SaveLog に渡された ctx の、保存した時点の取り消しと期限。返った後は保存の ctx が片付けで切れているので、その場で控える
type savedCtx struct {
	err         error
	deadline    time.Time
	hasDeadline bool
}

// spyLogger は出したログの件数を数える。
type spyLogger struct {
	warns  []string
	errors []string
}

func (s *spyLogger) Warn(msg string, _ ...any)  { s.warns = append(s.warns, msg) }
func (s *spyLogger) Error(msg string, _ ...any) { s.errors = append(s.errors, msg) }

func TestGuardedClient_CreateChatCompletion(t *testing.T) {
	ctx := context.Background()
	feature := "test_feature"

	tests := []struct {
		name           string
		config         *LLMFunctionConfig
		count          int
		mockClientResp *ChatResponse
		mockClientErr  error
		expectErr      bool
		expectLog      LogStatus
	}{
		{
			name: "正常系: 制限内",
			config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  10,
				IsActive:    true,
			},
			count:          5,
			mockClientResp: &ChatResponse{Content: "OK", InputTokens: 10, OutputTokens: 10},
			expectErr:      false,
			expectLog:      LogStatusSuccess,
		},
		{
			name: "異常系: 無効化されている",
			config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  10,
				IsActive:    false,
			},
			count:     0,
			expectErr: true,
			expectLog: LogStatusDisabled,
		},
		{
			name: "異常系: 上限超過",
			config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  10,
				IsActive:    true,
			},
			count:     10,
			expectErr: true,
			expectLog: LogStatusLimited,
		},
		{
			name: "正常系: 上限 -1 は無制限",
			config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  DailyLimitUnlimited,
				IsActive:    true,
			},
			count:          10000,
			mockClientResp: &ChatResponse{Content: "OK", InputTokens: 10, OutputTokens: 10},
			expectErr:      false,
			expectLog:      LogStatusSuccess,
		},
		{
			name: "異常系: 上限 0 は 1 回も呼ばない",
			config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  0,
				IsActive:    true,
			},
			count:     0,
			expectErr: true,
			expectLog: LogStatusLimited,
		},
		{
			name: "異常系: APIエラー",
			config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  10,
				IsActive:    true,
			},
			count:         5,
			mockClientErr: errors.New("API Error"),
			expectErr:     true,
			expectLog:     LogStatusFailed,
		},
		{
			// 1 回も送っていないので機能の日次上限（成功・失敗を数える）に数えない。エラーは返すので呼び出し元の通知は変わらない
			name: "異常系: chain 上の全モデルが日次枠切れで送らなかった",
			config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  10,
				IsActive:    true,
			},
			count:         5,
			mockClientErr: fmt.Errorf("start=gemini-3-flash-preview: %w", ErrDailyQuotaExhausted),
			expectErr:     true,
			expectLog:     LogStatusLimited,
		},
		{
			name:      "異常系: 設定なし",
			config:    nil,
			count:     0,
			expectErr: true,
			expectLog: LogStatusConfigMissing,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := &MockRepository{
				Config: tt.config,
				Count:  tt.count,
			}
			if tt.config == nil {
				mockRepo.ConfigErr = gorm.ErrRecordNotFound
			}

			mockClient := &MockInternalClient{
				Response: tt.mockClientResp,
				Err:      tt.mockClientErr,
			}

			client := NewGuardedClient(mockClient, mockRepo, feature, &spyLogger{})
			_, err := client.CreateChatCompletion(ctx, "prompt")

			if (err != nil) != tt.expectErr {
				t.Errorf("expectErr %v, got %v", tt.expectErr, err)
			}

			if tt.expectLog == LogStatusUnknown {
				if len(mockRepo.SavedLogs) != 0 {
					t.Errorf("expected 0 logs, got %d", len(mockRepo.SavedLogs))
				}
			} else {
				if len(mockRepo.SavedLogs) != 1 {
					t.Errorf("expected 1 log, got %d", len(mockRepo.SavedLogs))
				} else if mockRepo.SavedLogs[0].Status != tt.expectLog {
					t.Errorf("expected log status %v, got %v", tt.expectLog, mockRepo.SavedLogs[0].Status)
				}
			}
		})
	}
}

// TestGuardedClient_Available は、呼ぶ前の判定が呼び出し時の判定と同じ結果になり、LLM も llm_logs も触らないことを保証する。
// ブラウザを開く前の計画で何度も呼ぶので、ここで行を残すと判定のたびに limited の行が積み上がる。
func TestGuardedClient_Available(t *testing.T) {
	ctx := context.Background()
	active := func(limit int) *LLMFunctionConfig {
		return &LLMFunctionConfig{FuncFeature: "test_feature", DailyLimit: limit, IsActive: true}
	}

	tests := []struct {
		name      string
		config    *LLMFunctionConfig
		configErr error
		count     int
		countErr  error
		want      bool
		wantErr   bool
	}{
		{name: "上限に余裕があれば呼べる", config: active(10), count: 9, want: true},
		{name: "今日の上限に達していれば呼べない", config: active(10), count: 10, want: false},
		{name: "上限 -1 は無制限", config: active(DailyLimitUnlimited), count: 10000, want: true},
		{name: "上限 0 は呼べない", config: active(0), count: 0, want: false},
		{name: "緊急停止中は呼べない", config: &LLMFunctionConfig{FuncFeature: "test_feature", DailyLimit: 10, IsActive: false}, want: false},
		{name: "設定が無ければエラー", configErr: gorm.ErrRecordNotFound, want: false, wantErr: true},
		{name: "設定を読めなければエラー", configErr: errors.New("db down"), want: false, wantErr: true},
		{name: "回数を数えられなければエラー", config: active(10), countErr: errors.New("db down"), want: false, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &MockRepository{Config: tt.config, ConfigErr: tt.configErr, Count: tt.count, CountErr: tt.countErr}
			inner := &MockInternalClient{Response: &ChatResponse{Content: "OK"}}

			got, err := NewGuardedClient(inner, repo, "test_feature", &spyLogger{}).Available(ctx)

			if got != tt.want {
				t.Errorf("want %v, got %v", tt.want, got)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("wantErr %v, got %v", tt.wantErr, err)
			}
			if len(repo.SavedLogs) != 0 {
				t.Errorf("判定だけで llm_logs に %d 行書いた", len(repo.SavedLogs))
			}
			if inner.Calls != 0 {
				t.Errorf("判定だけで LLM を %d 回呼んだ", inner.Calls)
			}
		})
	}
}

// TestGuardedClient_RefusalErrors は、呼ばずに断った理由を呼び出し元が errors.Is で見分けられることを保証する。
// 理由ごとに番兵を分け、日次上限の番兵とは混ぜない（混ぜると SuppressIfLimitExceeded が緊急停止まで握りつぶす）。
// 設定を読めなかった（DB の失敗・ctx の切れ）のは断ったのではないので、どの番兵にも当てず llm_logs にも残さない
func TestGuardedClient_RefusalErrors(t *testing.T) {
	ctx := context.Background()
	active := &LLMFunctionConfig{FuncFeature: "test_feature", DailyLimit: 10, IsActive: true}

	tests := []struct {
		name      string
		config    *LLMFunctionConfig
		configErr error
		count     int
		wantIs    error // nil なら、どの番兵にも当たらない
		wantLog   LogStatus
	}{
		{name: "日次上限", config: active, count: 10, wantIs: ErrDailyLimitExceeded, wantLog: LogStatusLimited},
		{name: "緊急停止中", config: &LLMFunctionConfig{FuncFeature: "test_feature", DailyLimit: 10, IsActive: false}, wantIs: ErrFeatureDisabled, wantLog: LogStatusDisabled},
		{name: "設定の行が無い", configErr: gorm.ErrRecordNotFound, wantIs: ErrConfigMissing, wantLog: LogStatusConfigMissing},
		{name: "設定を読めない", configErr: context.DeadlineExceeded, wantIs: nil, wantLog: LogStatusUnknown},
	}
	sentinels := []error{ErrDailyLimitExceeded, ErrFeatureDisabled, ErrConfigMissing}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &MockRepository{Config: tt.config, ConfigErr: tt.configErr, Count: tt.count}
			inner := &MockInternalClient{Response: &ChatResponse{Content: "OK"}}

			_, err := NewGuardedClient(inner, repo, "test_feature", &spyLogger{}).CreateChatCompletion(ctx, "prompt")

			if err == nil {
				t.Fatal("断ったのに err が nil")
			}
			for _, s := range sentinels {
				if got, want := errors.Is(err, s), s == tt.wantIs; got != want {
					t.Errorf("errors.Is(err, %q) = %v, want %v（err: %v）", s, got, want, err)
				}
			}
			if errors.Is(tt.configErr, context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("設定を読めなかった原因を包んでいない: %v", err)
			}
			if inner.Calls != 0 {
				t.Errorf("断ったのに LLM を %d 回呼んだ", inner.Calls)
			}
			if tt.wantLog == LogStatusUnknown {
				if len(repo.SavedLogs) != 0 {
					t.Errorf("断ったのではないのに llm_logs に %d 行残した", len(repo.SavedLogs))
				}
			} else if len(repo.SavedLogs) != 1 || repo.SavedLogs[0].Status != tt.wantLog {
				t.Errorf("llm_logs = %+v, want status %v の 1 行", repo.SavedLogs, tt.wantLog)
			}
		})
	}
}

// TestGuardedClient_SaveLogDetachedFromCaller は、呼び出し元の ctx が切れても（要求の打ち切り・時間の上限・停止）記録を残すことを保証する。
// 払った呼び出しを記録し損ねると、日次上限の数え漏れと費用の追えない呼び出しになる。保存は期限つきにして、DB が詰まっても呼び出し元を止め続けない
func TestGuardedClient_SaveLogDetachedFromCaller(t *testing.T) {
	active := &LLMFunctionConfig{FuncFeature: "test_feature", DailyLimit: 10, IsActive: true}

	tests := []struct {
		name    string
		config  *LLMFunctionConfig
		inner   func(cancel context.CancelFunc) *MockInternalClient
		wantLog LogStatus
	}{
		{
			name:   "LLM が答えた直後に呼び出し元が切れても、成功を記録する",
			config: active,
			inner: func(cancel context.CancelFunc) *MockInternalClient {
				return &MockInternalClient{Response: &ChatResponse{Content: "OK"}, OnCall: cancel}
			},
			wantLog: LogStatusSuccess,
		},
		{
			name:   "呼び出し元が切れて LLM が失敗しても、失敗を記録する",
			config: active,
			inner: func(cancel context.CancelFunc) *MockInternalClient {
				return &MockInternalClient{Err: context.Canceled, OnCall: cancel}
			},
			wantLog: LogStatusFailed,
		},
		{
			name:   "切れた ctx で呼ばれて断っても、断ったことを記録する",
			config: &LLMFunctionConfig{FuncFeature: "test_feature", DailyLimit: 10, IsActive: false},
			inner: func(cancel context.CancelFunc) *MockInternalClient {
				cancel()
				return &MockInternalClient{}
			},
			wantLog: LogStatusDisabled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			repo := &MockRepository{Config: tt.config}

			_, _, _ = NewGuardedClient(tt.inner(cancel), repo, "test_feature", &spyLogger{}).CreateChatCompletionWithLog(ctx, &ChatRequest{Prompt: "prompt"})

			if len(repo.SavedLogs) != 1 || repo.SavedLogs[0].Status != tt.wantLog {
				t.Fatalf("llm_logs = %+v, want status %v の 1 行", repo.SavedLogs, tt.wantLog)
			}
			if ctx.Err() == nil {
				t.Fatal("前提: 呼び出し元の ctx が切れていない")
			}
			saved := repo.SavedCtxs[0]
			if saved.err != nil {
				t.Errorf("記録を切れた ctx で保存した: %v", saved.err)
			}
			if !saved.hasDeadline {
				t.Fatal("記録を期限なしの ctx で保存した")
			}
			if until := time.Until(saved.deadline); until <= 0 || until > saveLogTimeout {
				t.Errorf("保存の期限まで %v, want 0 より大きく %v 以下", until, saveLogTimeout)
			}
		})
	}
}

func TestGuardedClient_CreateChatCompletionWithLog(t *testing.T) {
	ctx := context.Background()
	feature := "test_with_log"

	t.Run("Memoがログに保存されること", func(t *testing.T) {
		mockRepo := &MockRepository{
			Config: &LLMFunctionConfig{
				FuncFeature: feature,
				DailyLimit:  100,
				IsActive:    true,
			},
			Count: 0,
		}
		mockClient := &MockInternalClient{
			Response: &ChatResponse{Content: "OK"},
		}

		client := NewGuardedClient(mockClient, mockRepo, feature, &spyLogger{})
		req := &ChatRequest{Prompt: "hello", Memo: "test-memo"}
		_, _, err := client.CreateChatCompletionWithLog(ctx, req)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(mockRepo.SavedLogs) != 1 {
			t.Fatalf("expected 1 log, got %d", len(mockRepo.SavedLogs))
		}
		if mockRepo.SavedLogs[0].Memo != "test-memo" {
			t.Errorf("expected memo 'test-memo', got '%s'", mockRepo.SavedLogs[0].Memo)
		}
		if mockRepo.SavedLogs[0].InputContent != "hello" {
			t.Errorf("expected input 'hello', got '%s'", mockRepo.SavedLogs[0].InputContent)
		}
	})

	groupTests := map[string]struct {
		want    string
		groupID string
	}{
		"GroupID を渡せばログに保存する":    {want: "helpful-c7", groupID: "helpful-c7"},
		"GroupID を渡さなければ空（NULL）": {want: "", groupID: ""},
	}
	for name, tc := range groupTests {
		t.Run(name, func(t *testing.T) {
			mockRepo := &MockRepository{Config: &LLMFunctionConfig{FuncFeature: feature, DailyLimit: 100, IsActive: true}}
			client := NewGuardedClient(&MockInternalClient{Response: &ChatResponse{Content: "OK"}}, mockRepo, feature, &spyLogger{})

			if _, _, err := client.CreateChatCompletionWithLog(ctx, &ChatRequest{Prompt: "hello", GroupID: tc.groupID}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(mockRepo.SavedLogs) != 1 {
				t.Fatalf("expected 1 log, got %d", len(mockRepo.SavedLogs))
			}
			got := mockRepo.SavedLogs[0].GroupID
			if got != tc.want {
				t.Errorf("GroupID = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("上限で断った呼び出しのログにも GroupID を残す", func(t *testing.T) {
		mockRepo := &MockRepository{Config: &LLMFunctionConfig{FuncFeature: feature, DailyLimit: 0, IsActive: true}}
		client := NewGuardedClient(&MockInternalClient{}, mockRepo, feature, &spyLogger{})

		_, _, err := client.CreateChatCompletionWithLog(ctx, &ChatRequest{Prompt: "hello", GroupID: "helpful-c7"})

		if !IsDailyLimitExceeded(err) {
			t.Fatalf("err = %v, want daily limit exceeded", err)
		}
		if len(mockRepo.SavedLogs) != 1 || mockRepo.SavedLogs[0].GroupID != "helpful-c7" {
			t.Errorf("limited のログの GroupID が残っていない: %+v", mockRepo.SavedLogs)
		}
	})
}

func TestGuardedClient_SaveLogFailure(t *testing.T) {
	ctx := context.Background()
	feature := "test_save_log_failure"

	mockRepo := &MockRepository{
		Config:     &LLMFunctionConfig{FuncFeature: feature, DailyLimit: 100, IsActive: true},
		SaveLogErr: errors.New("db is down"),
	}
	mockClient := &MockInternalClient{Response: &ChatResponse{Content: "OK"}}
	spy := &spyLogger{}

	client := NewGuardedClient(mockClient, mockRepo, feature, spy)
	got, err := client.CreateChatCompletion(ctx, "prompt")

	if err != nil {
		t.Fatalf("ログの保存に失敗しても応答は返す: err = %v", err)
	}
	if got != "OK" {
		t.Errorf("got = %q, want %q", got, "OK")
	}
	if len(spy.errors) != 1 {
		t.Errorf("ERROR ログ = %d 件, want 1 件: %v", len(spy.errors), spy.errors)
	}
}

func TestLogHandle_UpdateValidationFailure(t *testing.T) {
	markInvalid := func(ctx context.Context, h *LogHandle) { h.MarkAsInvalid(ctx, errors.New("json parse")) }
	markValid := func(ctx context.Context, h *LogHandle) { h.MarkAsValid(ctx) }

	tests := []struct {
		name       string
		updateErr  error
		mark       func(ctx context.Context, h *LogHandle)
		expectWarn int
	}{
		{name: "MarkAsInvalid の書き込み失敗は WARN に出す", updateErr: errors.New("db is down"), mark: markInvalid, expectWarn: 1},
		{name: "MarkAsValid の書き込み失敗は WARN に出す", updateErr: errors.New("db is down"), mark: markValid, expectWarn: 1},
		{name: "書き込めたときは何も出さない", updateErr: nil, mark: markInvalid, expectWarn: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			feature := "test_update_validation"
			mockRepo := &MockRepository{
				Config:    &LLMFunctionConfig{FuncFeature: feature, DailyLimit: 100, IsActive: true},
				UpdateErr: tt.updateErr,
			}
			spy := &spyLogger{}
			client := NewGuardedClient(&MockInternalClient{Response: &ChatResponse{Content: "OK"}}, mockRepo, feature, spy)

			_, handle, err := client.CreateChatCompletionWithLog(ctx, &ChatRequest{Prompt: "prompt"})
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			tt.mark(ctx, handle)

			if len(spy.warns) != tt.expectWarn {
				t.Errorf("WARN ログ = %d 件, want %d 件: %v", len(spy.warns), tt.expectWarn, spy.warns)
			}
		})
	}
}
