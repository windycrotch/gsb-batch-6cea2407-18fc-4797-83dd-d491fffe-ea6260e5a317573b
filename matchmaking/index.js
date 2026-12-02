'use strict';

/**
 * Reliable matchmaking subsystem — public API.
 *
 * const { MatchmakingService, MemoryStore, PersistentStore, SubscriptionHub } = require('./matchmaking');
 */

const store = require('./store');
const hub = require('./hub');
const service = require('./service');

module.exports = {
  // store
  MemoryStore: store.MemoryStore,
  PersistentStore: store.PersistentStore,
  Transaction: store.Transaction,
  MatchmakingError: store.MatchmakingError,
  ValidationError: store.ValidationError,
  UniqueViolation: store.UniqueViolation,
  InjectedFailure: store.InjectedFailure,
  QUEUE_STATUS: store.QUEUE_STATUS,
  GAME_STATUS: store.GAME_STATUS,
  activeQueueKey: store.activeQueueKey,
  randomId: store.randomId,
  // subscriptions / outbox
  SubscriptionHub: hub.SubscriptionHub,
  Channel: hub.Channel,
  NotificationDispatcher: hub.NotificationDispatcher,
  // service
  MatchmakingService: service.MatchmakingService,
  DEFAULT_QUEUE_ID: service.DEFAULT_QUEUE_ID,
  MATCH_EVENT_TYPE: service.MATCH_EVENT_TYPE,
};
