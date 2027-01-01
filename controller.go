package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

type entry struct {
	*route
	listener net.Listener
}
type controller struct {
	ctx             context.Context
	dir, host, csrf string
	demo            bool
	interval        time.Duration
	workers         map[string]channel
	mu              sync.Mutex
	speedMu         sync.Mutex
	entries         map[string]entry
}

func newController(ctx context.Context, dir, host string, demo bool, interval time.Duration, workers map[string]channel) *controller {
	return &controller{ctx: ctx, dir: dir, host: host, demo: demo, interval: interval, workers: workers, csrf: randomID(), entries: map[string]entry{}}
}

func (c *controller) save(rules []Rule) error {
	if c.demo {
		return nil
	}
	data, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(c.dir, ".rules-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(c.dir, "routes.json"))
}
func (c *controller) load() error {
	var rules []Rule
	if c.demo {
		rules = []Rule{
			{"demo1", "远程 NAS", "100.80.0.21", 22000, 23001, "prefer-relay", true},
			{"demo2", "工作站", "100.80.0.22", 22000, 23002, "prefer-relay", true},
			{"demo3", "笔记本", "100.80.0.23", 22000, 23003, "latency", true},
		}
	} else {
		data, err := os.ReadFile(filepath.Join(c.dir, "routes.json"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = json.Unmarshal(data, &rules); err != nil {
			return err
		}
	}
	for _, rule := range rules {
		if rule.ID == "" {
			return errors.New("empty route id")
		}
		if _, err := c.apply(rule, false, true); err != nil {
			return err
		}
	}
	return nil
}

func (c *controller) apply(rule Rule, remove, loading bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return "", errors.New("服务正在退出")
	}
	prev, exists := c.entries[rule.ID]
	if loading && exists {
		return "", errors.New("路由 ID 重复")
	}
	if !loading && rule.ID != "" && !exists || remove && !exists {
		return "", errors.New("路由不存在")
	}
	if !remove {
		if err := rule.validate(); err != nil {
			return "", err
		}
		if rule.ID == "" {
			rule.ID = randomID()[:16]
		}
	}
	rules := make([]Rule, 0, len(c.entries)+1)
	for id, e := range c.entries {
		if id == rule.ID {
			continue
		}
		other := e.snapshot().Rule
		if !remove && rule.Listen == other.Listen {
			return "", errors.New("本地端口已分配给其他规则")
		}
		rules = append(rules, other)
	}
	var ln net.Listener
	if !remove {
		rules = append(rules, rule)
		if rule.Enabled && !c.demo {
			if exists && prev.listener != nil && prev.snapshot().Listen == rule.Listen {
				ln = prev.listener
			} else {
				var err error
				ln, err = net.Listen("tcp4", net.JoinHostPort(c.host, strconv.Itoa(rule.Listen)))
				if err != nil {
					return "", fmt.Errorf("无法绑定本地端口 %d", rule.Listen)
				}
			}
		}
	}
	if !loading {
		sort.Slice(rules, func(i, j int) bool { return rules[i].Listen < rules[j].Listen })
		if err := c.save(rules); err != nil {
			if ln != nil && ln != prev.listener {
				ln.Close()
			}
			return "", errors.New("保存失败，请检查数据目录写入权限")
		}
	}
	if exists {
		if prev.listener != nil && prev.listener != ln {
			prev.listener.Close()
		}
		prev.stop()
		delete(c.entries, rule.ID)
	}
	if !remove {
		r := makeRoute(c.ctx, rule, c.workers)
		c.entries[rule.ID] = entry{r, ln}
		if rule.Enabled {
			go r.run(c.interval)
			if ln != nil && ln != prev.listener {
				go c.accept(rule.ID, ln)
			}
		}
	}
	return rule.ID, nil
}

func (c *controller) accept(id string, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		c.mu.Lock()
		e, ok := c.entries[id]
		c.mu.Unlock()
		if !ok || e.listener != ln {
			conn.Close()
			continue
		}
		go e.serve(conn)
	}
}

func (c *controller) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		if e.listener != nil {
			e.listener.Close()
		}
		e.stop()
	}
	c.entries = map[string]entry{}
}

type State struct {
	CSRF       string          `json:"csrf"`
	Demo       bool            `json:"demo"`
	ListenHost string          `json:"listenHost"`
	Nodes      map[string]Node `json:"nodes"`
	Routes     []View          `json:"routes"`
}

func (c *controller) state(ctx context.Context) State {
	s := State{c.csrf, c.demo, c.host, make(map[string]Node), []View{}}
	c.mu.Lock()
	for _, e := range c.entries {
		s.Routes = append(s.Routes, e.snapshot())
	}
	c.mu.Unlock()
	sort.Slice(s.Routes, func(i, j int) bool { return s.Routes[i].Listen < s.Routes[j].Listen })
	ch := make(chan Node, 1)
	status := func(name string) Node {
		n, err := c.workers[name].Status(ctx)
		if err != nil {
			return Node{Name: name, State: "Error"}
		}
		return n
	}
	go func() { ch <- status("relay") }()
	s.Nodes["auto"] = status("auto")
	s.Nodes["relay"] = <-ch
	return s
}

type demoChannel struct{ relay bool }

func (d demoChannel) Status(context.Context) (Node, error) {
	if d.relay {
		return Node{Name: "demo-relay", IP: "100.80.0.12", State: "Running"}, nil
	}
	return Node{Name: "demo-auto", IP: "100.80.0.11", State: "Running"}, nil
}
func (d demoChannel) Probe(_ context.Context, ip string) (Probe, error) {
	if d.relay {
		if ip == "100.80.0.22" {
			return Probe{"derp", 159, "demo"}, nil
		}
		return Probe{"peer-relay", 46, "203.0.113.24:40000"}, nil
	}
	if ip == "100.80.0.21" {
		return Probe{"direct", 121, "192.0.2.11:41641"}, nil
	}
	return Probe{"direct", 19, "192.0.2.12:41641"}, nil
}
func (d demoChannel) Dial(context.Context, string) (net.Conn, error) {
	return nil, errors.New("demo mode")
}
