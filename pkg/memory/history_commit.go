package memory

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// appendHistoryMessages commits the byte checkpoint only after the appended
// data is synced. Only our own journal authorizes rollback of complete rows;
// an external tail is preserved without claiming capture provenance for it.
func (s *JSONLStore) appendHistoryMessages(key string, messages []providers.Message, meta SessionMeta) error {
	_, err := s.appendHistoryMessagesFor(key, messages, meta, false)
	return err
}

func (s *JSONLStore) appendHistoryMessagesWithReceipts(
	key string,
	messages []providers.Message,
	meta SessionMeta,
) ([]CommittedHistoryMessage, error) {
	return s.appendHistoryMessagesFor(key, messages, meta, true)
}

func (s *JSONLStore) appendHistoryMessagesFor(
	key string,
	messages []providers.Message,
	meta SessionMeta,
	requireReceipt bool,
) ([]CommittedHistoryMessage, error) {
	return s.appendHistoryMessagesOutcome(key, messages, meta, requireReceipt, false, nil)
}

func (s *JSONLStore) appendHistoryMessagesOutcome(
	key string,
	messages []providers.Message,
	meta SessionMeta,
	requireReceipt bool,
	qualifyContent bool,
	outcome *historyAppendOutcome,
) ([]CommittedHistoryMessage, error) {
	if err := s.requireSessionLock(key); err != nil {
		return nil, err
	}
	original, err := s.readMeta(key)
	if err != nil {
		return nil, err
	}
	var reset bool
	if original, reset, err = s.reconcileMissingPublicHistory(key, original); err != nil {
		return nil, err
	}
	if reset {
		// The caller read meta before the reset: from here the Version 0 append rebuilds the view.
		clearPublicHistoryView(&meta)
	}
	original, meta, err = s.contentAppendMetadata(key, original, meta)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(s.jsonlPath(key), os.O_RDWR, 0o644)
	if errors.Is(err, os.ErrNotExist) {
		// Only this successful exclusive create proves the old transcript is
		// gone. A concurrent creator is ambiguous and must retry from disk.
		file, err = os.OpenFile(s.jsonlPath(key), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
		if err == nil {
			if _, statErr := os.Stat(s.metaPath(key)); errors.Is(statErr, os.ErrNotExist) {
				marked, markerErr := s.hasHistoryRecoveryMarker(key)
				if markerErr != nil {
					return nil, errors.Join(markerErr, file.Close())
				}
				// A complete deletion retires cached state; a surviving witness
				// still fences sources removed by an unaware writer.
				witness, witnessErr := s.readHistoryOrderWitness(key, true)
				recoveryRequired := marked || witnessErr != nil || witness.present
				now := time.Now()
				original = SessionMeta{Key: key, HistoryRecoveryRequired: recoveryRequired}
				meta = SessionMeta{
					Key: key, CreatedAt: now, UpdatedAt: now, HistoryRecoveryRequired: recoveryRequired,
				}
				resetHistoryGeneration(&meta)
				s.metaMu.Lock()
				delete(s.metaCache, sanitizeKey(key))
				if !marked {
					// A complete physical deletion also retires a warm cache's latch.
					delete(s.historyMarkers, sanitizeKey(key))
				}
				s.metaMu.Unlock()
			} else if statErr != nil || original.Count != 0 || original.HistoryBytes != nil {
				file.Close()
				return nil, errors.Join(ErrHistoryCursor, statErr)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("memory: open jsonl for append: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	legacyCount := meta.Count
	offset, err := historyAppendOffset(file, &meta, info.Size())
	if err != nil && !errors.Is(err, ErrHistoryCursor) {
		return nil, err
	}
	proofErr := err
	if proofErr == nil && meta.HistoryOrderVersion == 0 && meta.Count != legacyCount {
		proofErr = ErrHistoryOrderUnavailable
	}
	appendMeta := meta
	ordered := make([]providers.Message, len(messages))
	if proofErr == nil {
		for index, message := range messages {
			ordered[index], proofErr = s.allocateHistoryOrder(key, message, &meta)
			if proofErr != nil {
				if errors.Is(proofErr, ErrHistoryOrderExhausted) {
					return nil, proofErr
				}
				break
			}
		}
	}
	if proofErr != nil {
		if !isHistoryProofError(proofErr) {
			// Failure to read a source does not prove lost continuity. Return
			// it before changing bytes, counters, witnesses or the durable fence.
			return nil, proofErr
		}
		if requireReceipt {
			return nil, errors.Join(
				fmt.Errorf("%w: %w", ErrHistoryReceiptUnavailable, proofErr),
				s.markHistoryRecoveryRequired(key, &meta),
			)
		}
		// Keep content and physical bookkeeping without reconstructing a lost
		// stream/counter or calling a new zero-proof row genuine legacy.
		meta = appendMeta
		meta.HistoryRecoveryRequired = true
		if err != nil {
			meta.HistoryBytes = nil
			offset, err = historyAppendOffset(file, &meta, info.Size())
			if err != nil {
				return nil, err
			}
		}
		for index, message := range messages {
			ordered[index] = messageWithHistoryOrder(message, HistoryOrderProof{})
		}
	}
	messages = s.projectPublicCommits(ordered, &meta)
	if meta.HistoryRecoveryRequired {
		if operationErr := s.markHistoryRecoveryRequired(key, &meta); operationErr != nil {
			return nil, operationErr
		}
		// The durable marker overlays readMeta, but OLD/NEW fingerprints must
		// describe the actual metadata that preceded this append.
		original, err = s.readRecoveryMeta(key)
		if errors.Is(err, os.ErrNotExist) {
			original, err = SessionMeta{Key: key}, nil
		}
		if err != nil {
			return nil, err
		}
		if original.Key == "" {
			original.Key = key
		}
		meta.HistoryDigest, meta.HistoryTip = "", ""
	}
	messages = s.projectPublicCommits(messages, &meta)
	data, err := marshalHistoryJSONL(messages, meta)
	if err != nil {
		return nil, err
	}
	var receipts []CommittedHistoryMessage
	if !meta.HistoryRecoveryRequired {
		receipts, err = committedHistoryMessages(data)
		if err != nil {
			return nil, err
		}
	}
	if meta.Count == 0 && offset == 0 && !meta.HistoryRecoveryRequired {
		meta.HistoryDigest = emptyHistoryDigest
	}
	for _, message := range messages {
		if validHistoryDigest(meta.HistoryDigest) {
			meta.HistoryDigest, err = appendHistoryDigest(meta.HistoryDigest, message)
			if err != nil {
				return nil, err
			}
		}
		meta.Count++
		if !meta.HistoryRecoveryRequired {
			meta.HistoryTip = message.HistoryID
		}
	}
	end := offset + int64(len(data))
	meta.HistoryBytes = &end
	if err = s.prepareContentAppend(key, original, &meta, data, offset, qualifyContent); err != nil {
		return nil, err
	}
	publicChange, publicErr := s.preparePublicAppend(key, original, &meta, messages, offset)
	if publicErr != nil {
		return nil, publicErr
	}
	storage, err := s.prepareContentStorage(key, original, &meta, true)
	if err != nil {
		return nil, err
	}
	if commitErr := s.beginHistoryWrite(context.Background(), key, historyWriteRecovery{
		Meta: original, Next: meta, AppendOffset: &offset, Storage: storage, Public: publicChange.Recovery,
	}); commitErr != nil {
		if errors.Is(commitErr, ErrHistoryReceiptUnavailable) {
			meta = appendMeta
			if markerErr := s.markHistoryRecoveryRequired(key, &meta); markerErr != nil {
				return nil, errors.Join(commitErr, markerErr)
			}
			if !requireReceipt {
				// The failed witness phase recovered OLD before this input's
				// bytes. Retry once with the durable content-only fence; that
				// branch neither allocates order nor activates a witness.
				return s.appendHistoryMessagesOutcome(key, messages, meta, false, qualifyContent, outcome)
			}
		}
		return nil, commitErr
	}
	// beginHistoryWrite ended by proving the lock still held (checkSessionLock):
	// a holder that lost its lease does not reach this truncate.
	// Discard only an incomplete suffix. Complete external rows are before
	// offset, so even a failure of this append rolls back to their preserved EOF.
	if truncateErr := file.Truncate(offset); truncateErr != nil {
		return nil, errors.Join(truncateErr, s.recoverFailedHistoryWrite(key))
	}
	if _, seekErr := file.Seek(offset, io.SeekStart); seekErr != nil {
		return nil, errors.Join(seekErr, s.recoverFailedHistoryWrite(key))
	}
	written, err := file.Write(data)
	if err == nil && written != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = s.appendContentStorageWrite(storage)
	}
	if err == nil {
		err = s.writePublicChange(key, publicChange)
	}
	if err == nil {
		err = s.writeMeta(key, meta)
	}
	if err == nil {
		err = s.ensureContentDomain(key, original, meta)
	}
	if err == nil {
		err = s.finishHistoryWrite(key)
	}
	if err != nil {
		committed, recoveryErr := s.recoverExpectedHistoryContentCommit(context.Background(), key, meta)
		if !committed {
			return nil, errors.Join(err, recoveryErr)
		}
		if outcome != nil {
			outcome.committed, outcome.meta = true, copyMeta(meta)
		}
		if recoveryErr != nil && !onlyHistoryCleanupError(recoveryErr) {
			return nil, historyCommittedError(errors.Join(err, recoveryErr))
		}
		// The input is decided independently from order. Revalidate the live
		// witness before returning any pre-write receipt after recovery.
		if proofErr := s.prepareContentMutationOrderFence(key, &meta); proofErr != nil {
			return nil, historyCommittedError(proofErr)
		}
		if meta.HistoryRecoveryRequired {
			receipts = nil
			if requireReceipt {
				return nil, historyCommittedError(ErrHistoryOrderUnavailable)
			}
		}
		return receipts, nil
	}
	if outcome != nil {
		outcome.committed, outcome.meta = true, copyMeta(meta)
	}
	s.retireContentStorageWrite(context.Background(), key, storage, true)
	return receipts, nil
}

func (s *JSONLStore) rollbackHistoryAppend(key string, size int64) error {
	if err := s.requireSessionLock(key); err != nil {
		return err
	}
	file, err := os.OpenFile(s.jsonlPath(key), os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("memory: open append rollback: %w", err)
	}
	defer file.Close()
	if err := file.Truncate(size); err != nil {
		return fmt.Errorf("memory: truncate append rollback: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("memory: sync append rollback: %w", err)
	}
	return file.Close()
}

func historyAppendOffset(file *os.File, meta *SessionMeta, physicalBytes int64) (int64, error) {
	if meta.HistoryBytes != nil {
		if *meta.HistoryBytes < 0 || *meta.HistoryBytes > physicalBytes {
			return 0, ErrHistoryCursor
		}
		complete, err := hasCompleteHistoryTail(file, *meta.HistoryBytes, physicalBytes)
		if err != nil && !errors.Is(err, ErrHistoryCapacity) {
			return 0, err
		}
		if err == nil && !complete {
			return *meta.HistoryBytes, nil
		}
	}
	// An unowned complete tail cannot be rolled back to an older checkpoint.
	// Count physical rows for writer bookkeeping, without attesting origin or
	// order. Ordinary appends at an unchanged checkpoint do not rescan prefixes.
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(scanCommittedHistoryLine)
	var offset int64
	count := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		offset += int64(len(line))
		if len(bytes.TrimRight(line, "\r\n")) > 0 {
			count++
		}
		if errors.Is(historyRecordRecoveryRequired(line), ErrHistoryRecoveryRequired) {
			meta.HistoryRecoveryRequired = true
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	if count != meta.Count {
		meta.HistoryDigest, meta.HistoryTip = "", ""
	}
	if (meta.HistoryBytes != nil && offset > *meta.HistoryBytes) || count > meta.Count {
		meta.HistoryRecoveryRequired = true
	}
	meta.Count = count
	if meta.Skip > count {
		meta.Skip = count
	}
	return offset, nil
}

// Page/guard probes have a bounded budget. Append can fall back to the normal
// full committed-row scan when a large partial tail makes this inconclusive.
func hasCompleteHistoryTail(file *os.File, offset, physicalBytes int64) (bool, error) {
	if offset < 0 || offset > physicalBytes {
		return false, ErrHistoryCursor
	}
	if offset == physicalBytes {
		return false, nil
	}
	var last [1]byte
	if _, err := file.ReadAt(last[:], physicalBytes-1); err != nil {
		return false, err
	}
	if last[0] == '\n' {
		return true, nil
	}
	limit := min(physicalBytes-offset, int64(HistoryPageBytes))
	reader := io.NewSectionReader(file, offset, limit)
	buffer := make([]byte, historyReadBufferBytes)
	for {
		n, err := reader.Read(buffer)
		if bytes.IndexByte(buffer[:n], '\n') >= 0 {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, err
		}
	}
	if physicalBytes-offset > limit {
		return false, ErrHistoryCapacity
	}
	return false, nil
}

// Content lifecycle remains available without capture proofs. Reconcile the
// physical count and durably propagate the latch before a legitimate rewrite.
// The caller holds the session lock; our own journal is already resolved.
func (s *JSONLStore) prepareHistoryMutation(key string, meta *SessionMeta) error {
	if err := s.requireNoReadRecovery(key); err != nil {
		return err
	}
	file, err := os.Open(s.jsonlPath(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if _, err := historyAppendOffset(file, meta, info.Size()); err != nil {
		return err
	}
	if meta.HistoryRecoveryRequired {
		return s.markHistoryRecoveryRequired(key, meta)
	}
	return nil
}

// Automatic pruning and file deletion must not discard an unproven source.
func (s *JSONLStore) guardHistoryMutation(key string, meta SessionMeta) error {
	if err := s.prepareHistoryMutation(key, &meta); err != nil {
		return err
	}
	if meta.HistoryRecoveryRequired {
		return ErrHistoryRecoveryRequired
	}
	return nil
}

// Only a newline commits a physical row, including for legacy truncation scans.
func scanCommittedHistoryLine(data []byte, atEOF bool) (int, []byte, error) {
	if index := bytes.IndexByte(data, '\n'); index >= 0 {
		return index + 1, data[:index+1], nil
	}
	if atEOF {
		return len(data), nil, nil
	}
	return 0, nil, nil
}

func (s *JSONLStore) commitHistoryRewrite(key string, messages []providers.Message, meta SessionMeta) error {
	return s.commitHistoryRewriteFor(key, messages, meta, false)
}

func (s *JSONLStore) commitHistoryRewriteFor(
	key string,
	messages []providers.Message,
	meta SessionMeta,
	contentOnly bool,
) error {
	return s.commitHistoryRewriteData(key, messages, meta, contentOnly, nil)
}

func (s *JSONLStore) commitHistoryRewriteData(
	key string,
	messages []providers.Message,
	meta SessionMeta,
	contentOnly bool,
	cut *historyRawRewrite,
) error {
	original, err := s.readMeta(key)
	if err != nil {
		return err
	}
	if operationErr := s.prepareHistoryMutation(key, &original); operationErr != nil {
		return operationErr
	}
	if original.HistoryRecoveryRequired {
		meta.HistoryRecoveryRequired = true
		// The cache overlays the proof fence and reconciled row count. OLD
		// must instead fingerprint the metadata actually present on disk.
		original, err = s.readRecoveryMeta(key)
		if errors.Is(err, os.ErrNotExist) {
			original, err = SessionMeta{Key: key}, nil
		}
		if err != nil {
			return err
		}
		if original.Key == "" {
			original.Key = key
		}
	}
	if !meta.HistoryRecoveryRequired {
		if orderErr := validateHistoryMessageOrders(messages, meta); orderErr != nil {
			return orderErr
		}
	}
	previous, existed, err := s.readRawJSONL(key)
	if err != nil {
		return err
	}
	var data []byte
	if cut == nil {
		messages = s.projectPublicCommits(messages, &meta)
		data, err = marshalHistoryJSONL(messages, meta)
		if err != nil {
			return err
		}
	} else {
		data = cut.data
	}
	size := int64(len(data))
	meta.HistoryBytes = &size
	if err = s.prepareContentRewrite(key, original, &meta, data); err != nil {
		return err
	}
	clearPublicMedia := meta.publicHistoryClear
	var publicChange publicHistoryChange
	if cut != nil && cut.publicChange != nil {
		publicChange = *cut.publicChange
	} else if cut == nil {
		publicChange, err = s.preparePublicRewrite(key, original, &meta, messages)
	} else if cut.retainedPrefix {
		publicChange, err = s.preparePublicRetainedRewrite(key, original, &meta, messages)
	} else if cut.removed != nil {
		publicChange, err = s.preparePublicSuffixCut(key, original, &meta, cut.removed, int64(len(previous)))
	} else {
		publicChange, err = s.preparePublicRewrite(key, original, &meta, messages)
	}
	if err != nil {
		return err
	}
	storage, err := s.prepareContentStorage(key, original, &meta, false)
	if err != nil {
		return err
	}
	if commitErr := s.beginHistoryWrite(
		context.Background(),
		key,
		historyWriteRecovery{
			ClearPublicMedia: clearPublicMedia,
			Meta:             original,
			Next:             meta,
			Data:             previous,
			Existed:          existed,
			Storage:          storage,
			Public:           publicChange.Recovery,
		},
	); commitErr != nil {
		return commitErr
	}
	if writeErr := s.writeSessionFile(s.jsonlPath(key), data, 0o644); writeErr != nil {
		return errors.Join(writeErr, s.recoverFailedHistoryWrite(key))
	}
	err = s.writePublicChange(key, publicChange)
	if err == nil {
		err = s.writeMeta(key, meta)
	}
	if err == nil {
		err = s.ensureContentDomain(key, original, meta)
	}
	if err == nil && clearPublicMedia {
		err = s.deletePublicHistoryArtifacts(key)
	}
	if err == nil && contentOnly {
		orderMeta := copyMeta(meta)
		err = s.prepareContentMutationOrderFence(key, &orderMeta)
	}
	if err == nil {
		err = s.finishHistoryWrite(key)
	}
	if err != nil {
		var committed bool
		var recoveryErr error
		if contentOnly {
			committed, recoveryErr = s.recoverExpectedHistoryContentCommit(context.Background(), key, meta)
		} else {
			committed, recoveryErr = s.recoverExpectedHistoryCommit(key, meta, data)
		}
		if committed {
			if contentOnly {
				return recoveryErr
			}
			if recoveryErr != nil && !onlyHistoryCleanupError(recoveryErr) {
				return historyCommittedError(errors.Join(err, recoveryErr))
			}
			return nil
		}
		return errors.Join(err, recoveryErr)
	}
	s.retireContentStorageWrite(context.Background(), key, storage, true)
	return nil
}

func (s *JSONLStore) recoverExpectedHistoryCommit(key string, next SessionMeta, expectedData []byte) (bool, error) {
	decision, recoveryErr := s.recoverHistoryWriteFor(context.Background(), key, historyFailedWrite)
	decidedNew := decision == historyWriteNew
	if decision == historyWriteOld || (!decidedNew && recoveryErr == nil) {
		return false, recoveryErr
	}
	// Confirm the owning content write against its exact checkpoint; a later
	// independent witness failure cannot turn that applied write into OLD.
	current, readErr := s.readRecoveryMeta(key)
	if readErr != nil {
		return decidedNew, errors.Join(recoveryErr, readErr)
	}
	if !historyNewCheckpointMatches(current, next) {
		return false, errors.Join(recoveryErr, ErrHistoryOrderUnavailable)
	}
	actual, exists, sourceErr := s.readRawJSONL(key)
	if sourceErr != nil {
		return decidedNew, errors.Join(recoveryErr, sourceErr)
	}
	if !exists || !bytes.Equal(actual, expectedData) {
		return false, errors.Join(recoveryErr, ErrContentStateChanged)
	}
	if !decidedNew {
		return true, errors.Join(ErrHistoryInputCommitted, recoveryErr)
	}
	if current.HistoryOrderVersion != 0 && !current.HistoryRecoveryRequired {
		if witnessErr := s.probeHistoryOrderWitness(key, &current); witnessErr != nil {
			// The input may already be durable. Do not expose the pre-write
			// sentinel here: mirrored delivery must not retry this occurrence.
			return true, errors.Join(recoveryErr, fmt.Errorf(
				"%w: committed history witness unavailable: %w",
				ErrHistoryOrderUnavailable,
				witnessErr,
			))
		}
	}
	if recoveryErr != nil {
		log.Printf("memory: confirmed history commit has pending recovery cleanup: %v", recoveryErr)
	}
	return true, recoveryErr
}
