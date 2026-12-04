package core

import "bytes"

// The table of registered usernames is one value in the state (usernameIndexKey) and one map in
// the state processor (usernameToAddr). persistUsernameIndex encodes every entry, sorted, and
// updates the key, so the work of one call grows with the number of names. setAccount used to
// make that call on every account write: the work of one transaction, of a block and of the
// admission check of a gossiped transaction grew with the number of names registered on the
// chain (ledger PL-EXT-85).
//
// From UsernameIndexWriteOnChangeActivationHeight setAccount writes the table only when it is not
// known to equal what the state holds. usernameIndexClean is that knowledge:
//
//   - it is set only by a write made under the rule, right after persistUsernameIndex returned
//     without an error, when the state holds exactly the value of the table;
//   - it is cleared by every change of the table (setUsernameMapping, deleteUsernameMapping),
//     by every reset of the trie (ResetToRoot and the reset of the EVM path, which can leave the
//     state holding a value other than the table the processor carries: the table is not
//     reloaded), and it starts false in a new processor (a restart, a snapshot, a rebuild);
//   - a copy of the processor takes its value, because the copy takes the trie and the table.
//
// The only writers of usernameIndexKey are persistUsernameIndex and the unused ResetUsernameIndex
// of core/state, so while the flag is set an update with the encoded table would write the bytes
// the state already holds, which leaves the root where it is. Skipping that update changes the
// work, not the state: a processor whose flag is clear and one whose flag is set give the same
// root for the same transactions.
//
// The map itself is shared, not copied, when a processor is copied: Copy gives the copy the map
// the parent holds, so a copy costs the same however many names are registered (it used to copy
// every entry, once for each admitted transaction, each simulated call and each block). That is
// safe because a map a processor holds is never changed in place:
//
//   - setUsernameMapping and deleteUsernameMapping build a new map from the old one and replace
//     the processor's field with it, so a change reaches the processor that made it and no other;
//   - loadUsernameIndex builds its map apart and replaces the field with it;
//   - the address slices in a map are shared too, and no code writes into one: setUsernameMapping
//     stores a copy of the address it is given, and the readers (ResolveUsername,
//     persistUsernameIndex) copy a slice out before they hand it on.
//
// A map is therefore read by every processor that holds it and written by none, so the copy and
// the parent each see the table they had when the copy was made, whatever either does after it.

// persistUsernameIndexAfterWrite is the write setAccount makes after it changed the table of the
// account it wrote. Below the rule's height (and with no block context, where the height is 0) it
// is exactly persistUsernameIndex, as it always was.
func (sp *StateProcessor) persistUsernameIndexAfterWrite() error {
	if !ruleActiveAt(sp.validatorRules.UsernameIndexWriteOnChangeActivationHeight, sp.blockHeight()) {
		return sp.persistUsernameIndex()
	}
	if sp.usernameIndexClean {
		return nil
	}
	if err := sp.persistUsernameIndex(); err != nil {
		return err
	}
	sp.usernameIndexClean = true
	return nil
}

// cloneUsernameTable returns a new map holding the entries of table, with room for extra more.
// The address slices are shared with table (they are never written into, see above).
func cloneUsernameTable(table map[string][]byte, extra int) map[string][]byte {
	next := make(map[string][]byte, len(table)+extra)
	for name, addr := range table {
		next[name] = addr
	}
	return next
}

// setUsernameMapping makes username resolve to addr in the table. An entry that already says so is
// left alone, so writing the account of a wallet that has a name does not mark the table changed.
func (sp *StateProcessor) setUsernameMapping(username string, addr []byte) {
	if current, ok := sp.usernameToAddr[username]; ok && bytes.Equal(current, addr) {
		return
	}
	next := cloneUsernameTable(sp.usernameToAddr, 1)
	next[username] = append([]byte(nil), addr...)
	sp.usernameToAddr = next
	sp.usernameIndexClean = false
}

// deleteUsernameMapping removes username from the table, if it is there.
func (sp *StateProcessor) deleteUsernameMapping(username string) {
	if _, ok := sp.usernameToAddr[username]; !ok {
		return
	}
	next := cloneUsernameTable(sp.usernameToAddr, 0)
	delete(next, username)
	sp.usernameToAddr = next
	sp.usernameIndexClean = false
}
