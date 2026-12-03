package sds

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
)

const EventChanBufferSize = 1024

// ChannelLoadCorruptError identifies a channel whose persisted state failed to decode.
type ChannelLoadCorruptError struct {
	ChannelID string
}

func (e *ChannelLoadCorruptError) Error() string {
	return fmt.Sprintf("could not decode persisted SDS state for channel %q", e.ChannelID)
}

// Is reports whether target is ErrChannelLoadCorrupt, so that errors.Is
// matches it.
func (e *ChannelLoadCorruptError) Is(target error) bool {
	return target == ErrChannelLoadCorrupt
}

// ErrChannelLoadCorrupt means the persisted state of a channel failed to decode.
// Use errors.As with *ChannelLoadCorruptError to read the channel ID.
var ErrChannelLoadCorrupt = errors.New("persisted SDS channel state is corrupt")

// ErrNotSDS means the input could not be decoded as an SDS message.
// Callers supporting legacy unwrapped payloads may pass through only this error.
var ErrNotSDS = errors.New("payload is not a valid SDS message")

// ErrMessageRejected means the authorizer denied the incoming message.
var ErrMessageRejected = errors.New("SDS message rejected by authorizer")

// ErrAuthorizationFailed means the authorizer could not authorize the message.
// The authorizer's original error is logged by the manager.
var ErrAuthorizationFailed = errors.New("SDS message authorization failed")

// ErrInvalidArgument means an argument is invalid, for example an empty
// message or an empty channel ID.
var ErrInvalidArgument = errors.New("invalid SDS argument")

// ErrMessageTooLarge means the message to wrap exceeds the maximum size.
var ErrMessageTooLarge = errors.New("SDS message exceeds the maximum size")

// ErrPersistence means a persistence callback returned an error.
var ErrPersistence = errors.New("SDS persistence failed")

// ErrSerialization means SDS could not encode a message or its metadata.
var ErrSerialization = errors.New("SDS serialization failed")

// ErrDeserialization means SDS could not decode data other than an unwrapped
// payload, or unwrap failed unexpectedly.
var ErrDeserialization = errors.New("SDS deserialization failed")

// ErrOutOfMemory means SDS could not allocate the reliability manager.
var ErrOutOfMemory = errors.New("SDS is out of memory")

// ErrInternal means any other failure inside SDS, including a failure that
// the FFI layer reports without an error code.
var ErrInternal = errors.New("internal SDS failure")

type EventCallbacks struct {
	OnMessageReady               func(messageId MessageID, channelId string)
	OnMessageSent                func(messageId MessageID, channelId string)
	OnMessageExpired             func(messageId MessageID, channelId string)
	OnMissingDependencies        func(messageId MessageID, missingDeps []HistoryEntry, channelId string)
	OnRepairReady                func(message []byte, channelId string)
	RetrievalHintProvider        func(messageId MessageID) []byte
	ChannelRetrievalHintProvider func(messageId MessageID, channelId string) []byte
}

// Option configures a ReliabilityManager.
type Option func(*reliabilityManagerConfig)

type reliabilityManagerConfig struct {
	syncMessageInterval time.Duration
}

// WithSyncInterval sets the interval used to generate periodic sync messages.
// Zero uses the native default. Non-zero values must be positive whole milliseconds.
func WithSyncInterval(interval time.Duration) Option {
	return func(config *reliabilityManagerConfig) {
		config.syncMessageInterval = interval
	}
}

// ReliabilityManager represents an instance of a nim-sds ReliabilityManager
type ReliabilityManager struct {
	logger      *zap.Logger
	rmCtx       uintptr
	callbacks   EventCallbacks
	persistence PersistenceCallbacks
	// Native FFI requests can arrive from different OS-thread queues. Serialize
	// configuration changes with unwraps so registration is applied before a
	// later unwrap can reach the worker.
	authorizerConfigMu sync.RWMutex
	authorizerMu       sync.RWMutex
	authorizer         Authorizer
}

// The event callback sends back the rm ctx to know to which
// rm is the event being emited for. Since we only have a global
// callback in the go side, We register all the rm's that we create
// so we can later obtain which instance of `ReliabilityManager` it should
// be invoked depending on the ctx received
var rmRegistry map[uintptr]*ReliabilityManager

// rmRegistryMu guards rmRegistry. libsds invokes the global callbacks on its
// own worker/event threads, so reads from those callbacks race the register/
// unregister writes done on the goroutines that create and clean up managers.
var rmRegistryMu sync.RWMutex

func init() {
	rmRegistry = make(map[uintptr]*ReliabilityManager)
}

// lookupReliabilityManager resolves the manager for a ctx under the read lock.
// Used by the global callbacks, which run on libsds threads.
func lookupReliabilityManager(ctx uintptr) (*ReliabilityManager, bool) {
	rmRegistryMu.RLock()
	defer rmRegistryMu.RUnlock()
	rm, ok := rmRegistry[ctx]
	return rm, ok
}

func registerReliabilityManager(rm *ReliabilityManager) {
	rmRegistryMu.Lock()
	defer rmRegistryMu.Unlock()
	_, ok := rmRegistry[rm.rmCtx]
	if !ok {
		rmRegistry[rm.rmCtx] = rm
	}
}

func unregisterReliabilityManager(rm *ReliabilityManager) {
	rmRegistryMu.Lock()
	defer rmRegistryMu.Unlock()
	delete(rmRegistry, rm.rmCtx)
}

type jsonEvent struct {
	EventType string `json:"eventType"`
}

type msgEvent struct {
	MessageId MessageID `json:"messageId"`
	ChannelId string    `json:"channelId"`
}

type missingDepsEvent struct {
	MessageId   MessageID      `json:"messageId"`
	MissingDeps []HistoryEntry `json:"missingDeps"`
	ChannelId   string         `json:"channelId"`
}

// repairReadyEvent mirrors libsds' repair_ready JSON payload. nim-sds base64-
// encodes the message bytes, which encoding/json decodes back into []byte.
type repairReadyEvent struct {
	Message   []byte `json:"message"`
	ChannelId string `json:"channelId"`
}

func (rm *ReliabilityManager) RegisterCallbacks(callbacks EventCallbacks) {
	rm.callbacks = callbacks
}

func (rm *ReliabilityManager) OnEvent(eventStr string) {
	jsonEvent := jsonEvent{}
	err := json.Unmarshal([]byte(eventStr), &jsonEvent)
	if err != nil {
		rm.logger.Error("failed to unmarshal sds event string", zap.Error(err))
		return
	}

	switch jsonEvent.EventType {
	case "message_ready":
		rm.parseMessageReadyEvent(eventStr)
	case "message_sent":
		rm.parseMessageSentEvent(eventStr)
	case "message_expired":
		rm.parseMessageExpiredEvent(eventStr)
	case "missing_dependencies":
		rm.parseMissingDepsEvent(eventStr)
	case "repair_ready":
		rm.parseRepairReadyEvent(eventStr)
	}
}

func (rm *ReliabilityManager) OnCallbackError(callerRet int, err string) {
	rm.logger.Error("sds callback error",
		zap.Int("retCode", callerRet),
		zap.String("errMsg", err))
}

func (rm *ReliabilityManager) parseMessageReadyEvent(eventStr string) {
	msgEvent := msgEvent{}
	err := json.Unmarshal([]byte(eventStr), &msgEvent)
	if err != nil {
		rm.logger.Error("failed to parse message ready event", zap.Error(err))
	}

	if rm.callbacks.OnMessageReady != nil {
		rm.callbacks.OnMessageReady(msgEvent.MessageId, msgEvent.ChannelId)
	}
}

func (rm *ReliabilityManager) parseMessageSentEvent(eventStr string) {
	msgEvent := msgEvent{}
	err := json.Unmarshal([]byte(eventStr), &msgEvent)
	if err != nil {
		rm.logger.Error("failed to parse message sent event", zap.Error(err))
		return
	}

	if rm.callbacks.OnMessageSent != nil {
		rm.callbacks.OnMessageSent(msgEvent.MessageId, msgEvent.ChannelId)
	}
}

func (rm *ReliabilityManager) parseMessageExpiredEvent(eventStr string) {
	var event msgEvent
	if err := json.Unmarshal([]byte(eventStr), &event); err != nil {
		rm.logger.Error("failed to parse message expired event", zap.Error(err))
		return
	}

	if rm.callbacks.OnMessageExpired != nil {
		rm.callbacks.OnMessageExpired(event.MessageId, event.ChannelId)
	}
}

func (rm *ReliabilityManager) parseMissingDepsEvent(eventStr string) {
	missingDepsEvent := missingDepsEvent{}
	err := json.Unmarshal([]byte(eventStr), &missingDepsEvent)
	if err != nil {
		rm.logger.Error("failed to parse missing dependencies event", zap.Error(err))
		return
	}

	if rm.callbacks.OnMissingDependencies != nil {
		rm.callbacks.OnMissingDependencies(missingDepsEvent.MessageId, missingDepsEvent.MissingDeps, missingDepsEvent.ChannelId)
	}
}

func (rm *ReliabilityManager) parseRepairReadyEvent(eventStr string) {
	repairReadyEvent := repairReadyEvent{}
	err := json.Unmarshal([]byte(eventStr), &repairReadyEvent)
	if err != nil {
		rm.logger.Error("failed to parse repair ready event", zap.Error(err))
		return
	}

	if rm.callbacks.OnRepairReady != nil {
		rm.callbacks.OnRepairReady(repairReadyEvent.Message, repairReadyEvent.ChannelId)
	}
}
