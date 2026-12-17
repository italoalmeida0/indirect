package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

var (
	swarmMemberNameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,23}$`)
	swarmChannelNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	swarmShardNameRe   = regexp.MustCompile(`^(.+)-\d+$`)
	swarmObserverRe    = regexp.MustCompile(`^(?i)(monitor|narrator)(-\d+)?$`)
)

// isSwarmNameRune matches Antigravity's exact Unicode NAME_RUNE class: /[\p{L}\p{Nd}_-]/u.
func isSwarmNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

// validateSwarmMemberName validates a worker roster name:
// lowercase ^[a-z0-9][a-z0-9_-]{0,23}$, max 24 chars, rejecting reserved names
// "all", "coordinator", and "coordinator-*".
func validateSwarmMemberName(name string) error {
	if name == "" {
		return fmt.Errorf("worker name is required")
	}
	if len(name) > 24 {
		return fmt.Errorf("name %q is longer than 24 characters; name a worker after its job", name)
	}
	if !swarmMemberNameRe.MatchString(name) {
		return fmt.Errorf("invalid worker name %q: must be lowercase a-z, 0-9, -, _ starting with a letter or digit", name)
	}
	if name == "all" || name == "coordinator" || strings.HasPrefix(name, "coordinator-") {
		return fmt.Errorf("name %q is reserved and cannot be used for a worker", name)
	}
	return nil
}

// validateSwarmChannelName validates a channel name:
// ^[a-z][a-z0-9-]{0,23}$, excluding "main", "all", and "here".
func validateSwarmChannelName(name string) error {
	if name == "" {
		return fmt.Errorf("channel name is required")
	}
	if name == "main" || name == "all" || name == "here" {
		return fmt.Errorf("channel name %q is reserved", name)
	}
	if !swarmChannelNameRe.MatchString(name) {
		return fmt.Errorf("invalid channel name %q: must match ^[a-z][a-z0-9-]{0,23}$", name)
	}
	return nil
}

func isSwarmObserverRoleOrName(role, name string) bool {
	if role == swarmRoleMonitor {
		return true
	}
	if role != "" && role != swarmRoleWorker && role != swarmRoleCoordinator {
		return true
	}
	return swarmObserverRe.MatchString(strings.TrimSpace(name))
}

func isSwarmWildcardChannelRole(role, name string) bool {
	return role == swarmRoleCoordinator || isSwarmObserverRoleOrName(role, name)
}

func normalizeBoardChannel(ch string) string {
	ch = strings.ToLower(strings.TrimSpace(ch))
	if ch == "" {
		return "main"
	}
	return ch
}

// parsedMentions holds all deduplicated mention targets extracted from one board post.
type parsedMentions struct {
	Members          []string // resolved member names (exact + <prefix>-<digits> group matches)
	MentionAll       bool     // true if @all appeared at a word boundary
	Channels         []string // valid @#channel tokens (lowercased, excluding "main")
	InvalidMainPing  bool     // true if @#main appeared
	RawChannelTokens []string // every @#<token> seen (lowercased)
}

// parseBoardMentions scans text using Unicode NAME_RUNE word-boundary rules:
//   - Case-insensitive
//   - '@' must NOT be preceded by NAME_RUNE (so a@qa.com does NOT match @qa)
//   - '@all' sets MentionAll
//   - '@#<ch>' parses channel mention (recording '@#main' as InvalidMainPing)
//   - '@<tok>' matches exact roster name OR sharded members matching ^<tok>-\d+$
//     (so @qa matches qa-1 and qa-2, NOT qa-tools).
func parseBoardMentions(text string, roster map[string]*swarmMemberState) parsedMentions {
	runes := []rune(text)
	n := len(runes)
	var out parsedMentions
	seenMembers := map[string]bool{}
	seenChannels := map[string]bool{}
	seenRawCh := map[string]bool{}

	// Build case-insensitive exact and group-prefix lookup tables from roster.
	exactByLower := make(map[string]string, len(roster))
	groupByPrefix := map[string][]string{}
	for name := range roster {
		lower := strings.ToLower(name)
		exactByLower[lower] = name
		if m := swarmShardNameRe.FindStringSubmatch(lower); len(m) == 2 {
			groupByPrefix[m[1]] = append(groupByPrefix[m[1]], name)
		}
	}
	for k := range groupByPrefix {
		sort.Strings(groupByPrefix[k])
	}

	for i := 0; i < n; i++ {
		if runes[i] != '@' {
			continue
		}
		if i > 0 && isSwarmNameRune(runes[i-1]) {
			continue
		}
		if i+1 >= n {
			break
		}
		// Channel mention: @#<token>
		if runes[i+1] == '#' {
			j := i + 2
			for j < n && isSwarmNameRune(runes[j]) {
				j++
			}
			if j == i+2 {
				continue
			}
			tok := strings.ToLower(string(runes[i+2 : j]))
			if !seenRawCh[tok] {
				seenRawCh[tok] = true
				out.RawChannelTokens = append(out.RawChannelTokens, tok)
			}
			if tok == "main" {
				out.InvalidMainPing = true
			} else if validateSwarmChannelName(tok) == nil && !seenChannels[tok] {
				seenChannels[tok] = true
				out.Channels = append(out.Channels, tok)
			}
			i = j - 1
			continue
		}
		if !isSwarmNameRune(runes[i+1]) {
			continue
		}
		j := i + 1
		for j < n && isSwarmNameRune(runes[j]) {
			j++
		}
		tok := strings.ToLower(string(runes[i+1 : j]))
		i = j - 1

		if tok == "all" {
			out.MentionAll = true
			continue
		}
		if exact, ok := exactByLower[tok]; ok {
			if !seenMembers[exact] {
				seenMembers[exact] = true
				out.Members = append(out.Members, exact)
			}
		}
		if shards, ok := groupByPrefix[tok]; ok {
			for _, shard := range shards {
				if !seenMembers[shard] {
					seenMembers[shard] = true
					out.Members = append(out.Members, shard)
				}
			}
		}
	}
	return out
}

// extractBoardRefs parses #N sequence references at word boundaries (excluding @#N).
func extractBoardRefs(text string, maxSeq int) []int {
	if maxSeq <= 0 || !strings.ContainsRune(text, '#') {
		return nil
	}
	runes := []rune(text)
	n := len(runes)
	var refs []int
	seen := map[int]bool{}
	for i := 0; i < n; i++ {
		if runes[i] != '#' {
			continue
		}
		if i > 0 && (isSwarmNameRune(runes[i-1]) || runes[i-1] == '@') {
			continue
		}
		j := i + 1
		for j < n && runes[j] >= '0' && runes[j] <= '9' {
			j++
		}
		if j == i+1 {
			continue
		}
		if j < n && isSwarmNameRune(runes[j]) {
			continue
		}
		seq, err := strconv.Atoi(string(runes[i+1 : j]))
		if err == nil && seq >= 1 && seq <= maxSeq && !seen[seq] {
			seen[seq] = true
			refs = append(refs, seq)
		}
		i = j - 1
	}
	return refs
}

// ---- Historical Channel State Reconstruction (channelsAt / activeAt) ----

type channelRegistryState struct {
	Channels      map[string]*SwarmChannelInfo
	MemberChans   map[string][]string // member -> subscribed non-main channels (in subscription order)
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func dedupeChannelList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, raw := range in {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" || c == "main" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// rebuildChannelStateAt replays control rows with Seq <= upToSeq (if upToSeq <= 0,
// replays the entire log) to reconstruct exact historical channel definitions
// and per-member channel subscriptions at that sequence number.
func rebuildChannelStateAt(posts []SwarmBoardMessage, upToSeq int) channelRegistryState {
	st := channelRegistryState{
		Channels:    map[string]*SwarmChannelInfo{},
		MemberChans: map[string][]string{},
	}
	for _, p := range posts {
		if upToSeq > 0 && p.Seq > upToSeq {
			break
		}
		if p.Kind != swarmMsgKindControl || p.Control == nil {
			continue
		}
		ctrl := p.Control
		chName := strings.ToLower(strings.TrimSpace(ctrl.Channel))
		if chName == "" || chName == "main" {
			continue
		}
		switch ctrl.Op {
		case "create":
			info := &SwarmChannelInfo{
				Name:       chName,
				Topic:      ctrl.Topic,
				CreatedBy:  p.Agent,
				CreatedSeq: p.Seq,
				Members:    []string{},
			}
			st.Channels[chName] = info
		case "archive":
			if info, ok := st.Channels[chName]; ok {
				info.ArchivedSeq = p.Seq
			}
		case "subscribe", "unsubscribe":
			if _, ok := st.Channels[chName]; !ok {
				st.Channels[chName] = &SwarmChannelInfo{
					Name:       chName,
					CreatedBy:  p.Agent,
					CreatedSeq: p.Seq,
					Members:    []string{},
				}
			}
		}
		// Apply explicit Next snapshot if recorded on the control row (canonical).
		if len(ctrl.Next) > 0 {
			for mName, nextCh := range ctrl.Next {
				st.MemberChans[mName] = dedupeChannelList(nextCh)
			}
		} else if len(ctrl.Members) > 0 {
			for _, mName := range ctrl.Members {
				cur := st.MemberChans[mName]
				switch ctrl.Op {
				case "subscribe":
					st.MemberChans[mName] = dedupeChannelList(append(cloneStringSlice(cur), chName))
				case "unsubscribe":
					var filtered []string
					for _, c := range cur {
						if c != chName {
							filtered = append(filtered, c)
						}
					}
					st.MemberChans[mName] = filtered
				}
			}
		}
	}

	// Recompute channel.Members deterministically from MemberChans.
	for _, info := range st.Channels {
		info.Members = []string{}
	}
	memberNames := make([]string, 0, len(st.MemberChans))
	for m := range st.MemberChans {
		memberNames = append(memberNames, m)
	}
	sort.Strings(memberNames)
	for _, m := range memberNames {
		for _, c := range st.MemberChans[m] {
			if info, ok := st.Channels[c]; ok {
				info.Members = append(info.Members, m)
			}
		}
	}
	return st
}

// channelListSorted returns a sorted slice of channel infos from the full board log.
func channelListSorted(posts []SwarmBoardMessage) []SwarmChannelInfo {
	st := rebuildChannelStateAt(posts, 0)
	if len(st.Channels) == 0 {
		return nil
	}
	names := make([]string, 0, len(st.Channels))
	for name := range st.Channels {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]SwarmChannelInfo, 0, len(names))
	for _, name := range names {
		info := st.Channels[name]
		cp := *info
		cp.Members = append([]string(nil), info.Members...)
		if cp.Members == nil {
			cp.Members = []string{}
		}
		out = append(out, cp)
	}
	return out
}

// memberChannelsAt returns the effective channels visible to member at post seq:
//   - coordinator / monitor -> ["*"]
//   - workers -> ["main", <subscribed channels at seq>...]
func memberChannelsAt(posts []SwarmBoardMessage, seq int, memberName, role string, _ []string) []string {
	if isSwarmWildcardChannelRole(role, memberName) {
		return []string{"*"}
	}
	st := rebuildChannelStateAt(posts, seq)
	subs := st.MemberChans[memberName]
	out := make([]string, 0, 1+len(subs))
	out = append(out, "main")
	out = append(out, subs...)
	return out
}

// channelActiveAt reports whether channel exists and was not archived at seq.
func channelActiveAt(posts []SwarmBoardMessage, seq int, channel string) bool {
	ch := normalizeBoardChannel(channel)
	if ch == "main" {
		return true
	}
	st := rebuildChannelStateAt(posts, seq)
	info, ok := st.Channels[ch]
	if !ok {
		return false
	}
	return info.ArchivedSeq == 0 || (seq > 0 && seq < info.ArchivedSeq)
}

func memberSeesChannel(effective []string, channel string) bool {
	ch := normalizeBoardChannel(channel)
	for _, c := range effective {
		if c == "*" || c == ch {
			return true
		}
	}
	return false
}

// postDirectlyTargetsMember reports whether post mentions member via @name,
// @<prefix>, @all, or @#<channel> (when channel is active at post.Seq and
// member is subscribed to it or has wildcard role).
func postDirectlyTargetsMember(
	posts []SwarmBoardMessage,
	post SwarmBoardMessage,
	member *swarmMemberState,
	roster map[string]*swarmMemberState,
) bool {
	if post.Kind == swarmMsgKindControl || member == nil || member.Killed {
		return false
	}
	if strings.EqualFold(post.Agent, member.Name) {
		return false
	}
	pm := parseBoardMentions(post.Text, roster)
	if pm.MentionAll {
		return true
	}
	for _, m := range pm.Members {
		if strings.EqualFold(m, member.Name) {
			return true
		}
	}
	if len(pm.Channels) > 0 {
		chState := rebuildChannelStateAt(posts, post.Seq)
		for _, ch := range pm.Channels {
			info, ok := chState.Channels[ch]
			if !ok || info.ArchivedSeq > 0 {
				continue
			}
			if isSwarmWildcardChannelRole(member.Role, member.Name) {
				return true
			}
			for _, sub := range chState.MemberChans[member.Name] {
				if sub == ch {
					return true
				}
			}
		}
	}
	return false
}

// postWakesMember reports whether post is eligible to wake (or block park for)
// member given wakeMode ("mentions" or "anything").
func postWakesMember(
	posts []SwarmBoardMessage,
	post SwarmBoardMessage,
	member *swarmMemberState,
	wakeMode string,
	roster map[string]*swarmMemberState,
) bool {
	if post.Kind == swarmMsgKindControl || member == nil || member.Killed {
		return false
	}
	if strings.EqualFold(post.Agent, member.Name) {
		return false
	}
	if postDirectlyTargetsMember(posts, post, member, roster) {
		return true
	}
	if wakeMode == swarmWakeAnything {
		eff := memberChannelsAt(posts, post.Seq, member.Name, member.Role, member.Channels)
		return memberSeesChannel(eff, post.Channel)
	}
	return false
}

// postVisibleInDefaultFeed reports whether post is visible to member in a
// default read_board call (no explicit channel filter). Control rows are excluded.
func postVisibleInDefaultFeed(
	posts []SwarmBoardMessage,
	post SwarmBoardMessage,
	member *swarmMemberState,
	roster map[string]*swarmMemberState,
) bool {
	if post.Kind == swarmMsgKindControl {
		return false
	}
	if member == nil || isSwarmWildcardChannelRole(member.Role, member.Name) {
		return true
	}
	eff := memberChannelsAt(posts, post.Seq, member.Name, member.Role, member.Channels)
	if memberSeesChannel(eff, post.Channel) {
		return true
	}
	// Direct @name / @all / @#channel pings cross channels and stay visible.
	return postDirectlyTargetsMember(posts, post, member, roster)
}

// isCoordinatorDonePost reports whether post is a coordinator closing "[done]"
// post with NO @mentions (which closes the swarm and puts monitor dormant).
func isCoordinatorDonePost(post SwarmBoardMessage, roster map[string]*swarmMemberState) bool {
	if post.Kind == swarmMsgKindControl || post.Agent != swarmRoleCoordinator {
		return false
	}
	trimmed := strings.TrimSpace(post.Text)
	if !strings.HasPrefix(strings.ToLower(trimmed), "[done]") {
		return false
	}
	pm := parseBoardMentions(post.Text, roster)
	return !pm.MentionAll && len(pm.Members) == 0 && len(pm.Channels) == 0
}
