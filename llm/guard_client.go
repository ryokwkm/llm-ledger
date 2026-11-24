package llm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// 呼ばずに断った理由。呼び出し元は errors.Is で見分ける。
// 理由ごとに分けておき、日次上限の番兵に緊急停止や設定なしを混ぜない（SuppressIfLimitExceeded が待てば直る上限と取り違えて握りつぶすため）
var (
	ErrDailyLimitExceeded = errors.New("daily limit exceeded")                    // 当日の呼び出しが llm_function_configs.daily_limit に達した
	ErrFeatureDisabled    = errors.New("feature is currently disabled in config") // llm_function_configs.is_active が 0（緊急停止中）
	ErrConfigMissing      = errors.New("llm config is missing")                   // llm_function_configs にその機能の行が無い
)

// saveLogTimeout は llm_logs へ 1 行を保存するのを待つ上限。
// 保存は呼び出し元の ctx の取り消しから切り離すので、DB が詰まったときに呼び出し元を止め続けないよう、ここで期限を付け直す
const saveLogTimeout = 5 * time.Second

// Logger はこのパッケージがログを出すのに使う最小のインターフェース。
type Logger interface {
	Warn(msg string, keyvals ...any)
	Error(msg string, keyvals ...any)
}

func IsDailyLimitExceeded(err error) bool {
	return errors.Is(err, ErrDailyLimitExceeded)
}

// SuppressIfLimitExceeded は日次上限の超過だけを WARN に落として nil にし、それ以外のエラーはそのまま返す。
// 上限で止まるのは想定内なので、待って次の日に続ける呼び出し元が失敗として数えないようにする。
func SuppressIfLimitExceeded(logger Logger, err error) error {
	if IsDailyLimitExceeded(err) {
		logger.Warn("API呼び出し制限に達したため、待機します", "err", err)
		return nil
	}
	return err
}

type GuardedClient struct {
	inner   InternalClient
	repo    Repository
	feature string
	logger  Logger
}

func NewGuardedClient(inner InternalClient, repo Repository, feature string, logger Logger) *GuardedClient {
	return &GuardedClient{
		inner:   inner,
		repo:    repo,
		feature: feature,
		logger:  logger,
	}
}

func (c *GuardedClient) CreateChatCompletion(ctx context.Context, prompt string) (string, error) {
	req := &ChatRequest{
		Prompt: prompt,
	}
	resp, _, err := c.CreateChatCompletionWithLog(ctx, req)
	return resp, err
}

func (c *GuardedClient) CreateChatCompletionWithLog(ctx context.Context, req *ChatRequest) (string, *LogHandle, error) {
	// actualModel が空でなければそれを model_name に使い、空なら inner.ModelName() を使う。
	// FallbackGeminiClient のように起点モデル名と実際に応答したモデル名が乖離するケースを正しくログに残すための分岐。
	saveLog := func(status LogStatus, inputTokens, outputTokens int, content, actualModel string) int64 {
		modelName := c.inner.ModelName()
		if actualModel != "" {
			modelName = actualModel
		}
		log := &LLMLog{
			FuncFeature:   c.feature,
			GroupID:       req.GroupID,
			Memo:          req.Memo,
			Status:        status,
			InputTokens:   inputTokens,
			OutputTokens:  outputTokens,
			ModelName:     modelName,
			InputContent:  req.Prompt,
			OutputContent: content,
			AppStatus:     AppStatusUnknown,
			CreatedAt:     time.Now(),
		}
		// 呼び出し元の ctx が切れていても（要求の打ち切り・時間の上限・停止の合図）、払った呼び出しと断った呼び出しは記録に残す。
		// 残さないと日次上限の数えから漏れ、費用を追えない呼び出しになる。取り消しだけを外し、期限は saveLogTimeout で付け直す
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveLogTimeout)
		defer cancel()
		id, err := c.repo.SaveLog(saveCtx, log)
		if err != nil {
			// 応答は使えるので呼び出しは失敗にしない。ID が 0 のままだと後の MarkAsInvalid/MarkAsValid が何もしないので、ここで気づけるようにする。
			c.logger.Error("LLM ログを保存できませんでした（このログへの検証結果も記録されません）",
				"feature", c.feature, "status", status, "err", err)
		}
		return id
	}

	config, refusal, err := c.checkQuota(ctx)
	if err != nil {
		if refusal != LogStatusUnknown {
			saveLog(refusal, 0, 0, "", "")
		}
		return "", NewNoopLogHandle(), err
	}

	if req.MaxTokens == 0 {
		req.MaxTokens = config.MaxTokens
	}

	result, err := c.inner.CreateChatCompletionWithTokens(ctx, req)
	if err != nil {
		status := LogStatusFailed
		if errors.Is(err, ErrDailyQuotaExhausted) {
			// 1 回も送っていないので、機能の日次上限（成功と失敗を数える）に数えない。
			// 失敗で残すと、送れない試し直しだけで上限を使い切り、モデルの枠が戻っても呼べなくなる。
			status = LogStatusLimited
		}
		saveLog(status, 0, 0, fmt.Sprintf("Error: %v", err), "")
		return "", NewNoopLogHandle(), err
	}

	logID := saveLog(LogStatusSuccess, result.InputTokens, result.OutputTokens, result.Content, result.ActualModel)
	return result.Content, &LogHandle{ID: logID, repo: c.repo, logger: c.logger}, nil
}

// Available は今この機能を呼べるかを、LLM を呼ばず llm_logs にも書かずに返す。
// 今日の上限に達しているか緊急停止中なら false。設定が無い・設定を読めない・回数を数えられないときはエラーを返す（設定が無いときのエラーは ErrConfigMissing を包む）。
// 呼ぶ前にブラウザを開くなどの重い準備がある呼び出し元が、準備の前に断られると分かるようにするため。
func (c *GuardedClient) Available(ctx context.Context) (bool, error) {
	_, refusal, err := c.checkQuota(ctx)
	if refusal == LogStatusLimited || refusal == LogStatusDisabled {
		return false, nil
	}
	return err == nil, err
}

// checkQuota は呼び出し前の判定。呼べるなら設定を返し、呼べないならエラーと llm_logs に残すステータスを返す。
// 断ったときのエラーは理由ごとの番兵（ErrConfigMissing・ErrFeatureDisabled・ErrDailyLimitExceeded）を包む。
// 設定を読めなかった・回数を数えられなかったときは断ったのではないので、番兵を包まず、ステータスは LogStatusUnknown（行を残さない）。
// 呼び出し元の ctx の期限切れや DB の一時的な失敗を「設定なし」と記録しないため。
func (c *GuardedClient) checkQuota(ctx context.Context) (*LLMFunctionConfig, LogStatus, error) {
	config, err := c.repo.GetConfig(ctx, c.feature)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, LogStatusConfigMissing, fmt.Errorf("%w for %s: %w", ErrConfigMissing, c.feature, err)
	}
	if err != nil {
		return nil, LogStatusUnknown, fmt.Errorf("failed to get llm config for %s: %w", c.feature, err)
	}

	if !config.IsEnabled() {
		return nil, LogStatusDisabled, fmt.Errorf("%w: %s", ErrFeatureDisabled, c.feature)
	}

	count, err := c.repo.GetDailyUsageCount(ctx, c.feature)
	if err != nil {
		return nil, LogStatusUnknown, fmt.Errorf("failed to check usage count: %w", err)
	}

	if config.IsLimitExceeded(count) {
		return nil, LogStatusLimited, fmt.Errorf("%w for %s: current=%d, limit=%d", ErrDailyLimitExceeded, c.feature, count, config.DailyLimit)
	}
	return config, LogStatusUnknown, nil
}
