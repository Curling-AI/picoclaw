package cron

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/adhocore/gronx"
	"github.com/google/uuid"

	"github.com/sipeed/picoclaw/pkg/fileutil"
	"github.com/sipeed/picoclaw/pkg/utils"
)

type CronSchedule struct {
	Kind    string `json:"kind"`
	AtMS    *int64 `json:"atMs,omitempty"`
	EveryMS *int64 `json:"everyMs,omitempty"`
	Expr    string `json:"expr,omitempty"`
	TZ      string `json:"tz,omitempty"`
}

type CronPayload struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Command string `json:"command,omitempty"`
	Channel string `json:"channel,omitempty"`
	To      string `json:"to,omitempty"`
	// Model, when set, routes this job's agent turn to a dedicated model
	// (agents.defaults.cron_model) instead of the main one. Platform-set only
	// (e.g. the seeded memory-refresh job); the agent-facing cron tool leaves
	// it empty.
	Model string `json:"model,omitempty"`
	// Execution origin is assigned by the platform, never by the agent tool.
	LoopSlug  string `json:"loop_slug,omitempty"`
	RoundKind string `json:"round_kind,omitempty"`
	GoalID    string `json:"goal_id,omitempty"`
	// Connectors lists the canonical connector IDs this job uses. Record only:
	// it neither grants nor removes access when the job runs.
	Connectors []string `json:"connectors,omitempty"`
	// NotifyWhen is the condition a run's result must meet to be delivered;
	// runs where it does not hold end silently. (seucaranguejo fork)
	NotifyWhen string `json:"notify_when,omitempty"`
}

type CronJobState struct {
	NextRunAtMS *int64 `json:"nextRunAtMs,omitempty"`
	LastRunAtMS *int64 `json:"lastRunAtMs,omitempty"`
	LastStatus  string `json:"lastStatus,omitempty"`
	LastError   string `json:"lastError,omitempty"`
	// PausedBy names who paused the job when it was not its owner
	// (PausedByDailyLimit); resuming or pausing it again clears it.
	PausedBy string `json:"pausedBy,omitempty"`
	// SlowedFrom is the schedule Start replaced to meet the minimum interval;
	// a new schedule clears it.
	SlowedFrom *CronSchedule `json:"slowedFrom,omitempty"`
}

// PausedByDailyLimit marks a job Start paused to fit the daily run cap.
const PausedByDailyLimit = "daily_limit"

// MemoryRefreshJobName names the job the gateway seeds to curate memory.
const MemoryRefreshJobName = "memory-refresh"

type CronJob struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	Enabled        bool         `json:"enabled"`
	Schedule       CronSchedule `json:"schedule"`
	Payload        CronPayload  `json:"payload"`
	State          CronJobState `json:"state"`
	CreatedAtMS    int64        `json:"createdAtMs"`
	UpdatedAtMS    int64        `json:"updatedAtMs"`
	DeleteAfterRun bool         `json:"deleteAfterRun"`
	// SkipWhenIdle marca o job como dispensável quando nada aconteceu desde a
	// última execução. Só tem efeito se um IdleProbe estiver instalado; sem
	// probe o job roda sempre, que é o comportamento de quem usa o picoclaw
	// sozinho.
	SkipWhenIdle bool `json:"skipWhenIdle,omitempty"`
}

type CronStore struct {
	Version int       `json:"version"`
	Jobs    []CronJob `json:"jobs"`
}

type JobHandler func(job *CronJob) (string, error)

// IdleProbe responde se houve atividade relevante desde `since`.
//
// Existe para jobs cujo trabalho só faz sentido quando algo mudou — curar
// memória de uma conversa que não aconteceu gasta uma chamada de modelo para
// concluir que não havia nada a fazer.
//
// O picoclaw não sabe de onde vem essa resposta: quem embute decide (um banco,
// um arquivo, uma API). Sem probe instalado, jobs com SkipWhenIdle rodam
// normalmente — o mecanismo é opcional por construção, não por configuração.
//
// Erro é tratado como "pode ter havido atividade" e o job roda. Perder uma
// execução em silêncio é pior que pagar uma a mais.
type IdleProbe func(ctx context.Context, since time.Time) (ativo bool, err error)

// idleProbeTimeout limita a consulta de atividade. O probe está no caminho de
// execução do job: se a fonte estiver lenta, é melhor rodar o job do que
// segurar a agenda esperando resposta.
const idleProbeTimeout = 10 * time.Second

// maxConcurrentJobs bounds how many cron jobs execute at once. Jobs run in
// their own goroutines so one long-running job cannot dam the schedule
// (observed in prod: a 6h34min one-shot job blocked the entire cron service
// — morning jobs fired hours late and users saw their assistant as frozen).
// The bound keeps a burst of due jobs from stampeding the LLM provider.
const maxConcurrentJobs = 4

// missedRunGrace is how late a run may still fire when the service starts after
// its minute (a pod woken for it booted late). Older runs are stale: skipped.
const missedRunGrace = time.Hour

// storeLockTimeout bounds how long Start waits for another process's store
// lock; past it the service starts without replaying missed runs.
var storeLockTimeout = 5 * time.Second

var errStoreLocked = errors.New("cron store locked by another process")

type CronService struct {
	storePath            string
	store                *CronStore
	onJob                JobHandler
	onExecution          ExecutionHandler
	durableAdmission     bool
	admissionRetries     map[string]executionAdmission
	nextAdmissionSweepMS int64
	executionContext     context.Context
	mu                   sync.RWMutex
	running              bool
	stopChan             chan struct{}
	wakeChan             chan struct{}
	gronx                *gronx.Gronx
	minInterval          time.Duration
	maxRunsPerDay        int
	capExempt            func(job *CronJob) bool
	execSlots            chan struct{}
	idleProbe            IdleProbe
}

// SetIdleProbe instala (ou remove, com nil) a fonte de "houve atividade?".
//
// Fica fora do construtor porque é opcional: quem roda o picoclaw sozinho
// nunca chama isto, e os jobs seguem rodando como sempre rodaram.
func (cs *CronService) SetIdleProbe(p IdleProbe) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.idleProbe = p
}

// devePular diz se o job pode ser dispensado nesta rodada.
//
// Falha em qualquer ponto — sem probe, sem execução anterior, erro na consulta
// — devolve false: na dúvida o job roda.
// reagendarSemExecutar move o job para a próxima ocorrência sem tocar em
// LastRunAtMS.
//
// O watermark tem que continuar apontando para a última execução DE VERDADE:
// se cada pulo o adiantasse, a atividade ocorrida entre o último run e o pulo
// cairia fora da janela da próxima consulta, e essa memória nunca seria
// curada — o gate teria trocado gasto por perda silenciosa.
func (cs *CronService) reagendarSemExecutar(jobID string) {
	cs.rescheduleWithoutExecution(jobID, false)
}

func (cs *CronService) devePular(job *CronJob) bool {
	if !job.SkipWhenIdle {
		return false
	}
	// Job de disparo único é pedido explícito, não rotina: pular deixaria ele
	// pendente para sempre, porque não há próxima ocorrência para reagendar.
	if job.Schedule.Kind != "cron" {
		return false
	}
	cs.mu.RLock()
	probe := cs.idleProbe
	cs.mu.RUnlock()
	if probe == nil {
		return false
	}
	// Sem execução anterior não há janela para consultar: primeira vez roda.
	if job.State.LastRunAtMS == nil {
		return false
	}
	desde := time.UnixMilli(*job.State.LastRunAtMS)

	ctx, cancel := context.WithTimeout(context.Background(), idleProbeTimeout)
	defer cancel()
	ativo, err := probe(ctx, desde)
	if err != nil {
		log.Printf("[cron] probe de atividade falhou para '%s' (%v) — executando mesmo assim", job.Name, err)
		return false
	}
	return !ativo
}

func NewCronService(storePath string, onJob JobHandler) *CronService {
	cs := &CronService{
		storePath: storePath,
		onJob:     onJob,
		gronx:     gronx.New(),
		wakeChan:  make(chan struct{}),
		execSlots: make(chan struct{}, maxConcurrentJobs),
	}
	// Initialize and load store on creation
	cs.loadStore()
	return cs
}

func (cs *CronService) Start() error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if cs.running {
		return nil
	}

	missed, err := cs.loadAndClaimMissedRuns()
	if err != nil {
		return err
	}

	cs.stopChan = make(chan struct{})
	if cs.wakeChan == nil {
		cs.wakeChan = make(chan struct{})
	}
	cs.running = true
	go cs.runLoop(cs.stopChan)
	cs.dispatch(missed)

	return nil
}

// loadAndClaimMissedRuns holds the store lock from read to write so a second
// process starting over the same jobs.json (a rollout) reads the claim and
// does not replay the same missed occurrence.
func (cs *CronService) loadAndClaimMissedRuns() ([]string, error) {
	grace := missedRunGrace
	unlock, err := lockStore(cs.storePath, storeLockTimeout)
	switch {
	case errors.Is(err, errStoreLocked):
		// Without the claim another process may be replaying them: skipping
		// loses one catch-up, never doubles it or blocks the boot.
		log.Printf("[cron] store still locked after %s; skipping missed runs", storeLockTimeout)
		grace, unlock = 0, func() {}
	case err != nil:
		return nil, fmt.Errorf("failed to lock store: %w", err)
	}
	defer unlock()

	if err := cs.loadStore(); err != nil {
		return nil, fmt.Errorf("failed to load store: %w", err)
	}
	if err := cs.loadExecutionAdmissions(); err != nil {
		return nil, fmt.Errorf("load pending cron admissions: %w", err)
	}
	rewritten := cs.raiseShortSchedules(time.Now().UnixMilli())
	cs.pauseJobsPastCap()
	missed := cs.recomputeNextRuns(grace, rewritten)
	if err := cs.saveStoreUnsafe(); err != nil {
		return nil, fmt.Errorf("failed to save store: %w", err)
	}
	return missed, nil
}

func (cs *CronService) Stop() {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if !cs.running {
		return
	}

	cs.running = false
	if cs.stopChan != nil {
		close(cs.stopChan)
		cs.stopChan = nil
	}
}

func (cs *CronService) runLoop(stopChan chan struct{}) {
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	for {
		// every loop, recalculate the next wake time
		cs.mu.RLock()
		nextWake := cs.getNextWakeMS()
		cs.mu.RUnlock()

		var delay time.Duration
		now := time.Now().UnixMilli()

		if nextWake == nil {
			// no jobs, sleep for a long time (or until a new job is added)
			delay = time.Hour
		} else {
			diff := *nextWake - now
			if diff <= 0 {
				delay = 0
			} else {
				delay = time.Duration(diff) * time.Millisecond
			}
		}

		timer.Reset(delay)

		select {
		case <-stopChan:
			return
		case <-cs.wakeChan: // wake on new job or update
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			continue
		case <-timer.C:
			if err := cs.checkJobs(); err != nil {
				// A due job can remain due while a claim is unavailable or
				// another owner is running. Back off instead of spinning.
				timer.Reset(time.Second)
				select {
				case <-stopChan:
					return
				case <-timer.C:
				}
			}
		}
	}
}

func (cs *CronService) checkJobs() error {
	cs.mu.Lock()

	if !cs.running {
		cs.mu.Unlock()
		return nil
	}

	now := time.Now().UnixMilli()
	pruneAdmissions := cs.durableAdmission && cs.nextAdmissionSweepMS <= now
	if pruneAdmissions {
		cs.nextAdmissionSweepMS = now + admissionSweepInterval.Milliseconds()
	}
	dueJobIDs, claimErr := cs.claimDueJobsUnsafe(now)
	retries := cs.dueExecutionAdmissions(now)
	if claimErr != nil && !errors.Is(claimErr, errScheduledClaimInProgress) {
		log.Printf("[cron] failed to save due job claims: %v", claimErr)
		if !cs.durableAdmission {
			claimErr = nil
		}
	}

	cs.mu.Unlock()

	cs.dispatch(dueJobIDs)
	cs.dispatchExecutionAdmissions(retries)
	if pruneAdmissions {
		cs.pruneExecutionAdmissions(time.UnixMilli(now))
	}
	return claimErr
}

// dispatch runs jobs whose NextRunAtMS was already cleared and saved, each in
// its own goroutine so the scheduler loop keeps ticking while jobs run.
// Self-overlap of a single job is impossible by construction: its NextRunAtMS
// is only recomputed after executeJob completes.
func (cs *CronService) dispatch(jobIDs []string) {
	for _, jobID := range jobIDs {
		go func(id string) {
			cs.execSlots <- struct{}{}
			defer func() { <-cs.execSlots }()
			cs.executeJob(id, Scheduled)
		}(jobID)
	}
}

func (cs *CronService) executeJobByID(jobID string) {
	cs.executeJob(jobID, Scheduled)
}

func (cs *CronService) executeJob(jobID string, trigger Trigger) {
	cs.executeJobWithIdentity(jobID, trigger, "", time.Time{})
}

func (cs *CronService) executeJobWithIdentity(jobID string, trigger Trigger, runID string, startedAt time.Time) {
	cs.executeJobWithAdmission(jobID, trigger, runID, startedAt, runID != "")
}

func (cs *CronService) executeJobWithAdmission(
	jobID string,
	trigger Trigger,
	runID string,
	startedAt time.Time,
	manualIdentity bool,
) {
	startTime := time.Now().UnixMilli()

	cs.mu.RLock()
	handler, legacy, executionContext, durable := cs.onExecution, cs.onJob, cs.executionContext, cs.durableAdmission
	var callbackJob *CronJob
	for i := range cs.store.Jobs {
		job := &cs.store.Jobs[i]
		if job.ID == jobID {
			jobCopy := cloneCronJob(*job)
			callbackJob = &jobCopy
			break
		}
	}
	cs.mu.RUnlock()

	if callbackJob == nil {
		log.Printf("[cron] job %s not found, skipping", jobID)
		return
	}

	// Explicit manual runs express fresh user intent even when the recurring
	// background job has no activity to process. Idle optimization is scheduled-only.
	if trigger == Scheduled && (!durable || runID == "") && cs.devePular(callbackJob) {
		// Reagenda sem executar: o job continua vivo, só não gastou um turno
		// para descobrir que não havia trabalho.
		log.Printf("[cron] ⏭ pulando job '%s' (id: %s): nada aconteceu desde a última execução",
			callbackJob.Name, jobID)
		cs.reagendarSemExecutar(jobID)
		return
	}

	// Log job execution start
	log.Printf("[cron] ▶ executing job '%s' (id: %s, schedule: %s, channel: %s)",
		callbackJob.Name, jobID, callbackJob.Schedule.Kind, callbackJob.Payload.Channel)

	var err error
	if handler != nil {
		if runID == "" {
			runID = uuid.NewString()
		}
		if startedAt.IsZero() {
			startedAt = time.Now().UTC().Truncate(time.Microsecond)
		}
		if executionContext == nil {
			executionContext = context.Background()
		}
		execution := Execution{
			Progress:       nil,
			RunID:          runID,
			StartedAt:      startedAt,
			ManualIdentity: manualIdentity,
			Trigger:        trigger,
			Job:            callbackJob,
		}
		var admission *executionAdmission
		if durable {
			var release func()
			admission, execution.BeginEffects, release, err = cs.beginExecutionAdmission(execution)
			if release != nil {
				defer release()
			}
			if errors.Is(err, errExecutionAdmissionFinished) {
				if trigger == Scheduled {
					if restoreErr := cs.restoreCompletedJob(*admission); restoreErr != nil {
						log.Printf("[cron] failed to restore completed job %s: %v", jobID, restoreErr)
						admission.RetryAtMS = time.Now().Add(time.Second).UnixMilli()
						cs.queueExecutionAdmission(*admission)
					}
				}
				return
			}
			if admission != nil {
				execution.Deferred = admission.Retried
			}
		}
		if err == nil {
			_, err = handler(executionContext, execution)
		}
		if admission != nil {
			if deferred := new(
				deferredExecutionError,
			); errors.As(err, &deferred) &&
				admission.State == admissionPrepared {
				if deferredErr := cs.deferExecutionAdmission(admission, deferred.delay); deferredErr == nil {
					return
				} else {
					err = errors.Join(err, deferredErr)
				}
			}
			if err == nil && admission.State != admissionExecuting {
				err = errors.New("cron effects were not claimed")
			}
			err = errors.Join(err, cs.finishExecutionAdmission(admission))
		}
	} else if legacy != nil {
		_, err = legacy(callbackJob)
	}
	if errors.Is(err, ErrDuplicateExecution) {
		log.Printf("[cron] duplicate execution skipped for job %s", jobID)
		return
	}
	if errors.Is(err, ErrExecutionSuperseded) {
		if trigger == Scheduled {
			cs.rescheduleWithoutExecution(jobID, true)
		}
		return
	}

	execDuration := time.Now().UnixMilli() - startTime

	// Now acquire lock to update state
	cs.mu.Lock()
	defer cs.mu.Unlock()

	stored, unlock, storeErr := cs.schedulerStoreUnsafe()
	if storeErr != nil {
		log.Printf("[cron] failed to load store for completed job %s: %v", jobID, storeErr)
		return
	}
	defer unlock()

	var job *CronJob
	var jobIndex int
	for i := range stored.Jobs {
		if stored.Jobs[i].ID == jobID {
			job = &stored.Jobs[i]
			jobIndex = i
			break
		}
	}
	if job == nil {
		if cs.durableAdmission {
			cs.syncStoredJobUnsafe(jobID, nil)
			cs.notify()
		}
		log.Printf("[cron] job %s disappeared before state update", jobID)
		return
	}
	if cs.durableAdmission &&
		(!samePayload(job.Payload, callbackJob.Payload) || !sameSchedule(job.Schedule, callbackJob.Schedule)) {
		// The old effect did not execute the new version of the job.
		cs.syncStoredJobUnsafe(jobID, job)
		cs.notify()
		return
	}

	jobName := job.Name
	job.State.LastRunAtMS = &startTime
	job.UpdatedAtMS = time.Now().UnixMilli()

	if err != nil {
		job.State.LastStatus = "error"
		job.State.LastError = err.Error()
		log.Printf("[cron] ✗ job '%s' failed after %dms: %v", job.Name, execDuration, err)
	} else {
		job.State.LastStatus = "ok"
		job.State.LastError = ""
	}

	// Compute next run time
	var nextRunStr string
	if job.Schedule.Kind == "at" {
		if job.DeleteAfterRun {
			stored.Jobs = slices.Delete(stored.Jobs, jobIndex, jobIndex+1)
			job = nil
			nextRunStr = "(deleted)"
		} else {
			job.Enabled = false
			job.State.NextRunAtMS = nil
			nextRunStr = "(disabled)"
		}
	} else if !job.Enabled {
		// Pausado durante a execução (ou disparo manual de job pausado):
		// não re-agenda — senão a pausa ganharia um next-run fantasma.
		job.State.NextRunAtMS = nil
		nextRunStr = "(paused)"
	} else {
		nextRun := cs.computeNextRun(&job.Schedule, time.Now().UnixMilli())
		job.State.NextRunAtMS = nextRun
		if nextRun != nil {
			nextRunStr = time.UnixMilli(*nextRun).Format("2006-01-02 15:04:05")
		} else {
			nextRunStr = "(none)"
		}
	}

	if err == nil {
		log.Printf("[cron] ✓ job '%s' completed in %dms, next run: %s", jobName, execDuration, nextRunStr)
	}

	if err := writeCronStore(cs.storePath, stored); err != nil {
		log.Printf("[cron] failed to save store: %v", err)
	}
	if cs.durableAdmission {
		cs.syncStoredJobUnsafe(jobID, job)
	}

	// Jobs complete asynchronously now: the scheduler loop may be sleeping on
	// a stale horizon that predates this job's freshly computed next run.
	cs.notify()
}

// Hold the admission lock so a live winner has finished updating the store.
func (cs *CronService) restoreCompletedJob(admission executionAdmission) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	stored, unlock, err := cs.schedulerStoreUnsafe()
	if err != nil {
		return err
	}
	defer unlock()
	jobID := admission.Job.ID
	for i := range stored.Jobs {
		job := &stored.Jobs[i]
		if job.ID != jobID {
			continue
		}
		// The journal can reach finished before the winner saves the store.
		// Recover only the recurring schedule if that write never landed.
		if job.Enabled && job.Schedule.Kind != "at" && job.State.NextRunAtMS == nil &&
			(job.State.LastRunAtMS == nil || *job.State.LastRunAtMS < admission.StartedAt.UnixMilli()) {
			job.State.NextRunAtMS = cs.computeNextRun(&job.Schedule, time.Now().UnixMilli())
			if job.State.NextRunAtMS != nil {
				if err := writeCronStore(cs.storePath, stored); err != nil {
					return err
				}
			}
		}
		cs.syncStoredJobUnsafe(jobID, job)
		cs.notify()
		return nil
	}
	// A completed one-shot may already have been removed by the winner.
	cs.syncStoredJobUnsafe(jobID, nil)
	cs.notify()
	return nil
}

func (cs *CronService) rescheduleWithoutExecution(jobID string, onlyMissing bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	stored, unlock, err := cs.schedulerStoreUnsafe()
	if err != nil {
		log.Printf("[cron] failed to load store for rescheduling job %s: %v", jobID, err)
		return
	}
	defer unlock()
	for i := range stored.Jobs {
		job := &stored.Jobs[i]
		if job.ID != jobID {
			continue
		}
		if (job.Enabled || !cs.durableAdmission && !onlyMissing) && (!onlyMissing || job.State.NextRunAtMS == nil) {
			now := time.Now().UnixMilli()
			if next := cs.computeNextRun(&job.Schedule, now); !onlyMissing || next != nil {
				job.State.NextRunAtMS = next
				if !onlyMissing {
					job.UpdatedAtMS = now
				}
				if err := writeCronStore(cs.storePath, stored); err != nil {
					log.Printf("[cron] failed to save rescheduled job %s: %v", jobID, err)
				}
			}
		}
		if cs.durableAdmission {
			cs.syncStoredJobUnsafe(jobID, job)
		}
		cs.notify()
		return
	}
	if cs.durableAdmission {
		cs.syncStoredJobUnsafe(jobID, nil)
		cs.notify()
	}
}

func (cs *CronService) computeNextRun(schedule *CronSchedule, nowMS int64) *int64 {
	switch schedule.Kind {
	case "at":
		if schedule.AtMS != nil && *schedule.AtMS > nowMS {
			return schedule.AtMS
		}
		return nil
	case "every":
		if schedule.EveryMS == nil || *schedule.EveryMS <= 0 {
			return nil
		}
		next := nowMS + *schedule.EveryMS
		return &next
	case "cron":
		if schedule.Expr == "" {
			return nil
		}

		// Use gronx to calculate next run time
		now := time.UnixMilli(nowMS)
		nextTime, err := gronx.NextTickAfter(schedule.Expr, now, false)
		if err != nil {
			log.Printf("[cron] failed to compute next run for expr '%s': %v", schedule.Expr, err)
			return nil
		}

		nextMS := nextTime.UnixMilli()
		return &nextMS
	default:
		log.Printf("[cron] unknown schedule kind '%s'", schedule.Kind)
		return nil
	}
}

// wake up the loop to re-evaluate next wake time immediately (e.g. after add/update/remove jobs)
func (cs *CronService) notify() {
	select {
	case cs.wakeChan <- struct{}{}:
	default:
		// if the channel is full, it means the loop will wake up soon anyway, so we can skip sending
	}
}

// recomputeNextRuns returns the missed runs it claimed, those less than grace
// late, for the caller to dispatch once the claim is saved. Jobs in skip were
// just scheduled by raiseShortSchedules.
func (cs *CronService) recomputeNextRuns(grace time.Duration, skip map[string]bool) []string {
	now := time.Now().UnixMilli()
	var missed []string
	for i := range cs.store.Jobs {
		job := &cs.store.Jobs[i]
		if !job.Enabled || cs.hasAdmissionRetry(job.ID) || skip[job.ID] {
			continue
		}
		if late, ok := missedRun(job.State, now); ok {
			if late < grace {
				// Claimed like checkJobs does: cleared, and only recomputed
				// after the run, so a process reading it next skips it.
				log.Printf("[cron] job '%s' missed its run by %s; running it now", job.Name, late.Round(time.Second))
				job.State.NextRunAtMS = nil
				missed = append(missed, job.ID)
				continue
			}
			log.Printf("[cron] job '%s' missed its run by %s (grace %s); skipping to the next one",
				job.Name, late.Round(time.Second), grace)
		}
		from := now
		// A restart never brings a cron job closer to its last run than the minimum: a job
		// rewritten at an earlier boot is compliant now and would restart from now.
		// "every" already starts a whole interval after now.
		if last := job.State.LastRunAtMS; last != nil && cs.minInterval > 0 && job.Schedule.Kind == "cron" {
			if floor := *last + cs.minInterval.Milliseconds(); floor > now {
				from = floor - 1
			}
		}
		job.State.NextRunAtMS = cs.computeNextRun(&job.Schedule, from)
	}
	return missed
}

// missedRun reports how late the stored run is when it is due and never ran.
//
// checkJobs clears NextRunAtMS and saves before executing, so a run that
// started — even one cut short by a restart — is never repeated here.
func missedRun(state CronJobState, nowMS int64) (time.Duration, bool) {
	if state.NextRunAtMS == nil || *state.NextRunAtMS > nowMS {
		return 0, false
	}
	if state.LastRunAtMS != nil && *state.LastRunAtMS >= *state.NextRunAtMS {
		return 0, false
	}
	return time.Duration(nowMS-*state.NextRunAtMS) * time.Millisecond, true
}

func (cs *CronService) getNextWakeMS() *int64 {
	var nextWake *int64
	if cs.durableAdmission && cs.nextAdmissionSweepMS != 0 {
		at := cs.nextAdmissionSweepMS
		nextWake = &at
	}
	for _, job := range cs.store.Jobs {
		if job.Enabled && !cs.hasAdmissionRetry(job.ID) && job.State.NextRunAtMS != nil {
			if nextWake == nil || *job.State.NextRunAtMS < *nextWake {
				nextWake = job.State.NextRunAtMS
			}
		}
	}
	for _, admission := range cs.admissionRetries {
		if cs.admissionJobEnabled(admission) && (nextWake == nil || admission.RetryAtMS < *nextWake) {
			at := admission.RetryAtMS
			nextWake = &at
		}
	}
	return nextWake
}

func (cs *CronService) Load() error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.loadStore()
}

func (cs *CronService) SetOnJob(handler JobHandler) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.onJob = handler
}

func readCronStore(path string) (*CronStore, error) {
	store := &CronStore{
		Version: 1,
		Jobs:    []CronJob{},
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return store, err
	}
	return store, json.Unmarshal(data, store)
}

func (cs *CronService) loadStore() error {
	store, err := readCronStore(cs.storePath)
	cs.store = store
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// Start persists the loaded store before scheduling any execution. Repair
	// only the known legacy label; name maintenance is not job activity.
	for i := range cs.store.Jobs {
		job := &cs.store.Jobs[i]
		if _, prefixed := utils.StripAutomationRunPrefix(job.Name); prefixed {
			job.Name = utils.AutomationName(job.Name, job.Payload.Message)
		}
	}
	return nil
}

func (cs *CronService) saveStoreUnsafe() error {
	return writeCronStore(cs.storePath, cs.store)
}

func writeCronStore(path string, store *CronStore) error {
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}

	// Use unified atomic write utility with explicit sync for flash storage reliability.
	return fileutil.WriteFileAtomic(path, data, 0o600)
}

func (cs *CronService) AddJob(
	name string,
	schedule CronSchedule,
	message string,
	channel, to string,
) (*CronJob, error) {
	return cs.AddJobWithModel(name, schedule, message, channel, to, "")
}

// AddJobWithModel is AddJob plus a platform-fixed model override for the job's
// agent turn (Payload.Model). The platform sets the model; the agent-facing
// cron tool never does (it leaves Model empty in its own AddJobWithPayload call).
func (cs *CronService) AddJobWithModel(
	name string,
	schedule CronSchedule,
	message string,
	channel, to, model string,
) (*CronJob, error) {
	return cs.AddJobWithPayload(
		name,
		schedule,
		CronPayload{
			Kind:      "agent_turn",
			Message:   message,
			Channel:   channel,
			To:        to,
			Model:     model,
			Command:   "",
			LoopSlug:  "",
			RoundKind: "",
			GoalID:    "",
		},
	)
}

// AddJobWithPayload persists the whole payload atomically before the scheduler
// can admit the job. The agent-facing cron tool calls it too, and keeps the
// platform-owned fields (Model, LoopSlug, RoundKind, GoalID) empty itself: the
// boundary is that call site, not this API.
func (cs *CronService) AddJobWithPayload(name string, schedule CronSchedule, payload CronPayload) (*CronJob, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.addJobUnsafe(cs.newJob(name, schedule, payload))
}

// AddPausedJobWithPayload is AddJobWithPayload for a job that starts paused, in
// the same save: created enabled and paused after, a job due at once could run.
func (cs *CronService) AddPausedJobWithPayload(
	name string,
	schedule CronSchedule,
	payload CronPayload,
) (*CronJob, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	job := cs.newJob(name, schedule, payload)
	job.Enabled = false
	job.State.NextRunAtMS = nil
	return cs.addJobUnsafe(job)
}

func (cs *CronService) newJob(name string, schedule CronSchedule, payload CronPayload) CronJob {
	now := time.Now().UnixMilli()
	return CronJob{
		ID:       generateID(),
		Name:     utils.AutomationName(name, payload.Message),
		Enabled:  true,
		Schedule: schedule,
		Payload:  payload,
		State: CronJobState{
			NextRunAtMS: cs.computeNextRun(&schedule, now),
		},
		CreatedAtMS: now,
		UpdatedAtMS: now,
		// One-time tasks (at) should be deleted after execution
		DeleteAfterRun: schedule.Kind == "at",
	}
}

func (cs *CronService) addJobUnsafe(job CronJob) (*CronJob, error) {
	if err := checkInterval(job.Schedule, cs.minInterval); err != nil {
		return nil, err
	}
	if err := cs.checkRunCap(job); err != nil {
		return nil, err
	}
	cs.store.Jobs = append(cs.store.Jobs, job)
	if err := cs.saveStoreUnsafe(); err != nil {
		// Left in memory, the unsaved job would run, and the caller's retry would duplicate it.
		cs.store.Jobs = cs.store.Jobs[:len(cs.store.Jobs)-1]
		return nil, err
	}

	cs.notify()

	return &job, nil
}

func (cs *CronService) GetJob(jobID string) (*CronJob, bool) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()

	for i := range cs.store.Jobs {
		if cs.store.Jobs[i].ID == jobID {
			jobCopy := cloneCronJob(cs.store.Jobs[i])
			return &jobCopy, true
		}
	}
	return nil, false
}

func (cs *CronService) UpdateJob(job *CronJob) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	for i := range cs.store.Jobs {
		if cs.store.Jobs[i].ID == job.ID {
			previous := cs.store.Jobs[i]
			// Only a new schedule is checked: a job saved under a lower minimum
			// can still be renamed or paused until Start rewrites it.
			if !sameSchedule(previous.Schedule, job.Schedule) {
				if err := checkInterval(job.Schedule, cs.minInterval); err != nil {
					return err
				}
			}
			// Counted again when it starts to count (resumed, or an edit ends its
			// exemption) or runs differently; checkRunCap skips it if it does not count.
			if !cs.countsTowardCap(&previous) || !sameSchedule(previous.Schedule, job.Schedule) {
				if err := cs.checkRunCap(*job); err != nil {
					return err
				}
			}
			updated := cloneCronJob(*job)
			// The platform's marks follow the stored job, never the caller's copy.
			updated.State.PausedBy, updated.State.SlowedFrom = previous.State.PausedBy, previous.State.SlowedFrom
			if updated.Enabled || previous.Enabled {
				updated.State.PausedBy = ""
			}
			if !sameSchedule(previous.Schedule, updated.Schedule) {
				updated.State.SlowedFrom = nil
			}
			if _, prefixed := utils.StripAutomationRunPrefix(updated.Name); prefixed {
				updated.Name = utils.AutomationName(updated.Name, updated.Payload.Message)
			}
			now := time.Now().UnixMilli()
			updated.UpdatedAtMS = now
			if updated.Enabled {
				if previous.Enabled != updated.Enabled || !sameSchedule(previous.Schedule, updated.Schedule) {
					updated.State.NextRunAtMS = cs.computeNextRun(&updated.Schedule, now)
				}
			} else {
				updated.State.NextRunAtMS = nil
			}
			cs.store.Jobs[i] = updated
			if err := cs.saveStoreUnsafe(); err != nil {
				cs.store.Jobs[i] = previous
				return err
			}

			cs.notify()

			return nil
		}
	}
	return fmt.Errorf("job not found")
}

func cloneCronJob(job CronJob) CronJob {
	clone := job
	if job.Schedule.AtMS != nil {
		atMS := *job.Schedule.AtMS
		clone.Schedule.AtMS = &atMS
	}
	if job.Schedule.EveryMS != nil {
		everyMS := *job.Schedule.EveryMS
		clone.Schedule.EveryMS = &everyMS
	}
	if job.State.NextRunAtMS != nil {
		nextRunAtMS := *job.State.NextRunAtMS
		clone.State.NextRunAtMS = &nextRunAtMS
	}
	if job.State.LastRunAtMS != nil {
		lastRunAtMS := *job.State.LastRunAtMS
		clone.State.LastRunAtMS = &lastRunAtMS
	}
	if slowed := job.State.SlowedFrom; slowed != nil {
		schedule := cloneCronJob(CronJob{Schedule: *slowed}).Schedule
		clone.State.SlowedFrom = &schedule
	}
	clone.Payload.Connectors = slices.Clone(job.Payload.Connectors)
	return clone
}

func samePayload(a, b CronPayload) bool {
	return a.Kind == b.Kind && a.Message == b.Message && a.Command == b.Command &&
		a.Channel == b.Channel && a.To == b.To && a.Model == b.Model &&
		a.LoopSlug == b.LoopSlug && a.RoundKind == b.RoundKind && a.GoalID == b.GoalID &&
		a.NotifyWhen == b.NotifyWhen && slices.Equal(a.Connectors, b.Connectors)
}

func sameSchedule(a, b CronSchedule) bool {
	return a.Kind == b.Kind &&
		sameInt64(a.AtMS, b.AtMS) &&
		sameInt64(a.EveryMS, b.EveryMS) &&
		a.Expr == b.Expr &&
		a.TZ == b.TZ
}

func sameInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// RemoveJob, EnableJob and UpdateJob change the store only if it is saved:
// a change kept in memory alone was undone by the next restart, after the
// caller had reported the job removed, paused or edited.

// RemoveJob reports whether the job existed and was removed.
func (cs *CronService) RemoveJob(jobID string) (bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	previous := cs.store.Jobs
	if !cs.removeJobUnsafe(jobID) {
		return false, nil
	}
	if err := cs.saveStoreUnsafe(); err != nil {
		cs.store.Jobs = previous
		return false, err
	}

	cs.notify()

	return true, nil
}

// removeJobUnsafe changes memory only; the caller saves the store.
func (cs *CronService) removeJobUnsafe(jobID string) bool {
	before := len(cs.store.Jobs)
	var jobs []CronJob
	for _, job := range cs.store.Jobs {
		if job.ID != jobID {
			jobs = append(jobs, job)
		}
	}
	cs.store.Jobs = jobs
	return len(cs.store.Jobs) < before
}

// EnableJob returns a copy of the changed job, or nil if there is no such job.
func (cs *CronService) EnableJob(jobID string, enabled bool) (*CronJob, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	for i := range cs.store.Jobs {
		job := &cs.store.Jobs[i]
		if job.ID == jobID {
			previous := cloneCronJob(*job)
			if enabled && !job.Enabled {
				resumed := *job
				resumed.Enabled = true
				if err := cs.checkRunCap(resumed); err != nil {
					return nil, err
				}
			}
			job.State.PausedBy = "" // the owner's own resume or pause
			job.Enabled = enabled
			job.UpdatedAtMS = time.Now().UnixMilli()

			if enabled {
				job.State.NextRunAtMS = cs.computeNextRun(&job.Schedule, time.Now().UnixMilli())
			} else {
				job.State.NextRunAtMS = nil
			}

			if err := cs.saveStoreUnsafe(); err != nil {
				*job = previous
				return nil, err
			}

			cs.notify()

			jobCopy := cloneCronJob(*job)
			return &jobCopy, nil
		}
	}

	return nil, nil
}

// RunNow dispara um job imediatamente, sem tocar em Enabled — "executar
// agora" não deve des-pausar um job pausado (nem re-agendar: o pós-execução
// respeita Enabled). Respeita o limite de execuções concorrentes.
func (cs *CronService) RunNow(jobID string) bool {
	return cs.runNowWithIdentity(jobID, "", time.Time{})
}

func (cs *CronService) RunNowWithIdentity(jobID, runID string, startedAt time.Time) bool {
	if uuid.Validate(runID) != nil || runID == uuid.Nil.String() || startedAt.IsZero() {
		return false
	}
	cs.mu.RLock()
	hasHandler := cs.onExecution != nil
	cs.mu.RUnlock()
	if !hasHandler {
		return false
	}
	return cs.runNowWithIdentity(jobID, runID, startedAt)
}

func (cs *CronService) runNowWithIdentity(jobID, runID string, startedAt time.Time) bool {
	cs.mu.Lock()
	found := false
	for i := range cs.store.Jobs {
		if cs.store.Jobs[i].ID == jobID {
			found = true
			break
		}
	}
	cs.mu.Unlock()
	if !found {
		return false
	}

	go func() {
		cs.execSlots <- struct{}{}
		defer func() { <-cs.execSlots }()
		cs.executeJobWithIdentity(jobID, Manual, runID, startedAt)
	}()
	return true
}

func (cs *CronService) ListJobs(includeDisabled bool) []CronJob {
	cs.mu.RLock()
	defer cs.mu.RUnlock()

	if includeDisabled {
		// A copy, like the enabled-only branch: callers range over it after the
		// lock is released while the scheduler keeps writing to the store.
		return append([]CronJob(nil), cs.store.Jobs...)
	}

	var enabled []CronJob
	for _, job := range cs.store.Jobs {
		if job.Enabled {
			enabled = append(enabled, job)
		}
	}

	return enabled
}

func (cs *CronService) Status() map[string]any {
	cs.mu.RLock()
	defer cs.mu.RUnlock()

	var enabledCount int
	for _, job := range cs.store.Jobs {
		if job.Enabled {
			enabledCount++
		}
	}

	return map[string]any{
		"enabled":      cs.running,
		"jobs":         len(cs.store.Jobs),
		"nextWakeAtMS": cs.getNextWakeMS(),
	}
}

func generateID() string {
	// Use crypto/rand for better uniqueness under concurrent access
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// Fallback to time-based if crypto/rand fails
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
