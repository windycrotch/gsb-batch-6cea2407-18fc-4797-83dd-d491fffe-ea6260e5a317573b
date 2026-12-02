package game

import (
	"encoding/hex"
	"log"
)

// 注册表只保存在线连接；传输断开时必须Detach，避免保留离线会话。
func (s *Service) attachPlayer(c *Connection) {
	key := hex.EncodeToString(selectedOID(c))
	s.onlineMu.Lock()
	defer s.onlineMu.Unlock()
	if s.online == nil {
		s.online = map[string]map[*Connection]bool{}
	}
	if s.online[key] == nil {
		s.online[key] = map[*Connection]bool{}
	}
	s.online[key][c] = true
	c.onlineOID = key
	c.lastDailyCheckDay = socialDay(s.Now())
	// Handle已持连接锁，通知好友延迟至它的解锁defer，避免同时登入互锁。
	c.pendingSocialOIDs = append(c.pendingSocialOIDs, socialFriendOIDs(c.SelectedAvatarUnsafe().Progress.Social)...)
}

// Detach 是一条连接生命周期结束时的唯一清理入口。sync.Once 保证即使传输层
// defer 与显式调用重复进入，在线集合移除、真人租约清理、好友刷新以及
// 角色解绑通知都只执行一次——业务层对每条绑定连接恰好收到一次 unbind。
func (s *Service) Detach(c *Connection) {
	c.detachOnce.Do(func() { s.detachConnection(c) })
}

func (s *Service) detachConnection(c *Connection) {
	c.mu.Lock()
	friends := socialFriendOIDs(c.SelectedAvatarUnsafe().Progress.Social)
	roleKey := c.onlineOID
	roleBound := c.roleBound
	connID := c.sessionID
	gen := c.bindingGen
	s.onlineMu.Lock()
	if roleKey != "" {
		delete(s.online[roleKey], c)
		if len(s.online[roleKey]) == 0 {
			delete(s.online, roleKey)
		}
	} else {
		// 兜底：未经过 attachPlayer 的连接按指针从所有角色集合移除，
		// 不按角色键删除，避免误删同角色其他连接的记录。
		for key, set := range s.online {
			delete(set, c)
			if len(set) == 0 {
				delete(s.online, key)
			}
		}
	}
	c.onlineOID = ""
	c.pendingMailbox = nil
	c.pendingMailboxNotify = false
	c.pendingPlayerReload = false
	c.phase = Closed
	s.onlineMu.Unlock()
	c.mu.Unlock()
	// detach必须先释放自身连接锁，再令好友连接等待刷新；其他同角色连接仍计在线。
	s.removeHumanPresence(c)
	for _, oid := range friends {
		s.publishPlayerRefresh(oid)
	}
	// 角色绑定解绑：按连接身份+世代匹配。若新连接已接管同一角色，
	// UnbindConnection 只发旧连接的 superseded 解绑事件，不动新绑定。
	if roleBound && roleKey != "" {
		ev, cleared := s.bindings.UnbindConnection(roleKey, connID, gen, s.Now(), BindingReasonDisconnect)
		if ev.Superseded {
			log.Printf("角色 %s 旧连接 %s(世代%d) 迟到清理，新连接绑定仍有效，不解除新连接角色状态", roleKey, connID, gen)
		} else if cleared {
			log.Printf("角色 %s 连接 %s(世代%d) 已解绑，角色回到未绑定", roleKey, connID, gen)
		}
	}
}

// 只合并邮箱字段。版本较旧的通知不能覆盖随后成功领取的状态。
func (s *Service) publishMailbox(oid []byte, p Progress) { s.publishMailboxChange(oid, p, true) }

func (s *Service) publishMailboxChange(oid []byte, p Progress, notify bool, skip ...*Connection) {
	s.onlineMu.Lock()
	connections := []*Connection{}
	for c := range s.online[hex.EncodeToString(oid)] {
		connections = append(connections, c)
	}
	s.onlineMu.Unlock()
	for _, c := range connections {
		if len(skip) > 0 && c == skip[0] {
			continue
		}
		c.mu.Lock()
		if c.phase == Playing && p.MailRevision >= c.SelectedAvatarUnsafe().Progress.MailRevision && (c.pendingMailbox == nil || p.MailRevision >= c.pendingMailbox.MailRevision) {
			snapshot := CloneProgress(Progress{ShortMailInfo: p.ShortMailInfo, MailRevision: p.MailRevision})
			c.pendingMailbox = &snapshot
			c.pendingMailboxNotify = c.pendingMailboxNotify || notify
		}
		c.mu.Unlock()
	}
}

func (s *Service) flushMailbox(c *Connection) []Push {
	if c.pendingMailbox == nil || c.phase != Playing {
		return nil
	}
	snapshot := c.pendingMailbox
	notify := c.pendingMailboxNotify
	c.pendingMailbox = nil
	c.pendingMailboxNotify = false
	if snapshot.MailRevision < c.SelectedAvatarUnsafe().Progress.MailRevision {
		return nil
	}
	for i, av := range c.identity.Avatars {
		if av.Hostnum == c.hostnum {
			c.identity.Avatars[i].Progress.ShortMailInfo = snapshot.ShortMailInfo
			c.identity.Avatars[i].Progress.MailRevision = snapshot.MailRevision
		}
	}
	result := []Push{push("Avatar", "client_prop_changed", []any{"short_mail_info", mailProperties(snapshot.ShortMailInfo, s.Now().Unix())})}
	if notify {
		result = append(result, push("Avatar", "notify_new_mail"))
	}
	return result
}
