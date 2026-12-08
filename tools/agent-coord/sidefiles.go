package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// The state's two bulky parts live in their own files, so a change to a
// lease does not rewrite them:
//
//   - messages.jsonl: one message per line, appended as messages are posted.
//     Trimming (MaxMessages, MessageForget) happens in memory; the file is
//     rewritten from memory once it holds MaxMessages/2 more lines than kept.
//   - agents.json: who was seen, where and when. Last-seen times change on
//     every request, so they are written at most every AgentsSaveEvery; a
//     new agent or a changed directory is written at once.
//
// Older state files that still carry messages or agents are read and moved
// into these files on the first save.

// AgentsSaveEvery is how stale agents' last-seen times may be on disk.
const AgentsSaveEvery = 60 * time.Second

type sideFiles struct {
	agents        []byte    // agents, as last encoded
	agentsAt      time.Time // when; zero forces a new encoding
	agentsWritten []byte    // as in agents.json
	msgLines      int       // lines in messages.jsonl
	msgRewrite    bool      // the file must be rewritten (moved from an older state)
}

func (c *Coordinator) sidePath(name string) string {
	return filepath.Join(filepath.Dir(c.stateFile), name)
}

// loadSideFiles adds agents.json and messages.jsonl to the loaded state.
func (c *Coordinator) loadSideFiles() {
	s := c.State
	if data, err := os.ReadFile(c.sidePath("agents.json")); err == nil {
		var agents map[string]*AgentSeen
		if json.Unmarshal(data, &agents) == nil {
			for name, a := range agents {
				if a == nil {
					continue
				}
				if cur, ok := s.Agents[name]; !ok || a.LastSeen > cur.LastSeen {
					s.Agents[name] = a
				}
			}
			c.side.agentsWritten = bytes.TrimSpace(data)
		}
	}
	byID := map[int]*Message{}
	for _, m := range s.Messages { // an older state file's
		byID[m.ID] = m
		c.side.msgRewrite = true
	}
	if f, err := os.Open(c.sidePath("messages.jsonl")); err == nil {
		r := bufio.NewReader(f)
		for {
			line, err := r.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				c.side.msgLines++
				var m Message
				if json.Unmarshal(line, &m) == nil && m.ID > 0 {
					byID[m.ID] = &m
				}
			}
			if err != nil {
				break
			}
		}
		f.Close()
	}
	s.Messages = make([]*Message, 0, len(byID))
	for _, m := range byID {
		s.Messages = append(s.Messages, m)
	}
	sort.Slice(s.Messages, func(i, j int) bool { return s.Messages[i].ID < s.Messages[j].ID })
	if n := len(s.Messages); n > 0 {
		// A message appended just before a crash may be newer than the
		// saved counter: never reuse its ID.
		s.Next = max(s.Next, s.Messages[n-1].ID+1)
		if n > MaxMessages {
			s.Messages = append([]*Message{}, s.Messages[n-MaxMessages:]...)
		}
	}
}

// appendMessage adds a posted message to messages.jsonl.
func (c *Coordinator) appendMessage(m *Message) {
	if c.side.msgRewrite {
		return // the next save writes them all
	}
	line, err := json.Marshal(m)
	if err != nil {
		return
	}
	path := c.sidePath("messages.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		c.stderr("agent-coord: messages: %v", err)
		return
	}
	// Messages may include command arguments: private to the user.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		c.stderr("agent-coord: messages: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		c.stderr("agent-coord: messages: %v", err)
		return
	}
	c.side.msgLines++
}

// saveSideFiles writes agents.json when the agents changed (last-seen times
// at most every AgentsSaveEvery) and rewrites messages.jsonl once trimming
// left it long.
func (c *Coordinator) saveSideFiles() {
	e := &c.side
	if e.agents == nil || time.Since(e.agentsAt) >= AgentsSaveEvery {
		if data, err := json.Marshal(c.State.Agents); err == nil {
			e.agents, e.agentsAt = data, time.Now()
		}
	}
	if e.agents != nil && !bytes.Equal(e.agents, e.agentsWritten) {
		if c.writeAtomic("agents.json", e.agents) {
			e.agentsWritten = e.agents
		}
	}
	if e.msgRewrite || e.msgLines > len(c.State.Messages)+MaxMessages/2 {
		var buf bytes.Buffer
		for _, m := range c.State.Messages {
			if line, err := json.Marshal(m); err == nil {
				buf.Write(line)
				buf.WriteByte('\n')
			}
		}
		if c.writeAtomic("messages.jsonl", buf.Bytes()) {
			e.msgLines, e.msgRewrite = len(c.State.Messages), false
		}
	}
}

func (c *Coordinator) writeAtomic(name string, data []byte) bool {
	path := c.sidePath(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		c.stderr("agent-coord: %s: %v", name, err)
		return false
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		c.stderr("agent-coord: %s: %v", name, err)
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		c.stderr("agent-coord: %s: %v", name, err)
		return false
	}
	return true
}
