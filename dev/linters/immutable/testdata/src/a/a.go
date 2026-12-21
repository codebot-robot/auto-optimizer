// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package a

import "sync/atomic"

type Nested struct{ Label string }

func (n *Nested) SetLabel(s string) { n.Label = s }
func (n Nested) GetLabel() string   { return n.Label }

type Embedded struct{ Tag string }

func (e *Embedded) SetTag(s string) { e.Tag = s }

// PodInfo is immutable after creation.
// +immutable
type PodInfo struct { // want PodInfo:"immutable"
	Embedded
	Name      string
	IP        string
	Count     int
	Nested    Nested
	NestedPtr *Nested
	Arr       [2]Nested
}

type Holder struct{ Info *PodInfo }
type Wrapper struct{ PodInfo }
type Mutable struct{ Name string }

// +immutable
type MutableAlias = Mutable

var (
	sink    *PodInfo
	valSink PodInfo
	ch      = make(chan *PodInfo, 1)
)

func consumePtr(*PodInfo) {}
func consumeVal(PodInfo)  {}

func (p *PodInfo) ReadName() string { return p.Name }

func allowedConstruction(name, ip string, fast bool) *PodInfo {
	lit := &PodInfo{Name: name}
	lit.IP = ip
	lit.Count++
	lit.Count += 2
	lit.Nested.Label = "ok"
	if fast {
		return lit
	}
	lit.Name = "slow"
	_ = lit.Name

	n := new(PodInfo)
	*n = *lit
	n.IP = ip
	if n == lit {
		return n
	}

	var local PodInfo
	local = *n
	local.Name = name
	if local == *n {
		return &local
	}
	return lit
}

func allowedCASLoop(ptr *atomic.Pointer[PodInfo], name, ip string) {
	for {
		cur := ptr.Load()
		var next PodInfo
		if cur != nil {
			next = *cur
		}
		if name != "" {
			next.Name = name
		}
		if ip != "" {
			next.IP = ip
		}
		if cur != nil && next == *cur {
			return
		}
		if ptr.CompareAndSwap(cur, &next) {
			return
		}
	}
}

func allowedNamedReturnAndRebind(name string) (out PodInfo) {
	out.Name = name
	p := &PodInfo{Name: "first"}
	consumePtr(p)
	p = &PodInfo{Name: "second"}
	p.IP = "10.0.0.1"
	m := &Mutable{}
	m.Name = name
	return
}

func rejectedPostEscape(cond bool) {
	p := &PodInfo{Name: "a"}
	consumePtr(p)
	p.Name = "b"   // want "cannot mutate immutable struct PodInfo after it escapes"
	p.Count++      // want "cannot mutate immutable struct PodInfo after it escapes"
	p.Count += 1   // want "cannot mutate immutable struct PodInfo after it escapes"
	*p = PodInfo{} // want "cannot mutate immutable struct PodInfo after it escapes"

	v := PodInfo{Name: "a"}
	consumeVal(v)
	v.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"

	q := &PodInfo{}
	alias := q
	q.Name = "b"     // want "cannot mutate immutable struct PodInfo after it escapes"
	alias.Name = "c" // want "cannot mutate immutable struct PodInfo"

	var local PodInfo
	sink = &local
	local.Name = "b"  // want "cannot mutate immutable struct PodInfo after it escapes"
	local = PodInfo{} // want "cannot mutate immutable struct PodInfo after it escapes"

	h := Holder{}
	hf := &PodInfo{}
	h.Info = hf
	hf.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"

	s := &PodInfo{}
	_ = append([]*PodInfo(nil), s)
	s.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"

	m := &PodInfo{}
	mp := map[string]*PodInfo{"k": m}
	m.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"
	_ = mp

	c := &PodInfo{}
	ch <- c
	c.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"

	cl := &PodInfo{Name: "a"}
	fn := func() {
		cl.Name = "c" // want "cannot mutate immutable struct PodInfo"
	}
	cl.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"
	fn()

	b := &PodInfo{}
	if cond {
		consumePtr(b)
	}
	b.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"

	var loopVar PodInfo
	for range 2 {
		loopVar.Name = "a" // want "cannot mutate immutable struct PodInfo after it escapes"
		consumePtr(&loopVar)
	}

	rm := &PodInfo{}
	_ = rm.ReadName()
	rm.Name = "b" // want "cannot mutate immutable struct PodInfo after it escapes"
}

func (p *PodInfo) BadMethod() {
	p.Name = "bad" // want "cannot mutate immutable struct PodInfo"
	p.Count++      // want "cannot mutate immutable struct PodInfo"
	*p = PodInfo{} // want "cannot mutate immutable struct PodInfo"
}

func (p PodInfo) BadValueMethod() {
	p.Name = "bad" // want "cannot mutate immutable struct PodInfo"
}

func rejectedExternal(p *PodInfo, v PodInfo, h *Holder, w *Wrapper) {
	p.Name = "bad"         // want "cannot mutate immutable struct PodInfo"
	p.Count += 1           // want "cannot mutate immutable struct PodInfo"
	p.Count--              // want "cannot mutate immutable struct PodInfo"
	p.Nested.Label = "bad" // want "cannot mutate immutable struct PodInfo"
	*p = PodInfo{}         // want "cannot mutate immutable struct PodInfo"
	v.Name = "bad"         // want "cannot mutate immutable struct PodInfo"
	h.Info.Name = "bad"    // want "cannot mutate immutable struct PodInfo"
	w.Name = "bad"         // want "cannot mutate immutable struct PodInfo"
	valSink.Name = "bad"   // want "cannot mutate immutable struct PodInfo"
}

func rejectedAddressOfField(p *PodInfo, w *Wrapper) {
	_ = &p.Name         // want "cannot take address of field of immutable struct PodInfo"
	_ = &p.Nested.Label // want "cannot take address of field of immutable struct PodInfo"
	_ = p.Nested.GetLabel()
	p.NestedPtr.SetLabel("ok")
	_ = p.ReadName()
	_ = w.ReadName()

	p.Nested.SetLabel("bad") // want "cannot take address of field of immutable struct PodInfo"
	p.Arr[0].SetLabel("bad") // want "cannot take address of field of immutable struct PodInfo"
	p.SetTag("bad")          // want "cannot take address of field of immutable struct PodInfo"
	w.SetTag("bad")          // want "cannot take address of field of immutable struct PodInfo"
	_ = p.Nested.SetLabel    // want "cannot take address of field of immutable struct PodInfo"
	s := p.Arr[:]            // want "cannot slice array field of immutable struct PodInfo"
	s[0].Label = "bad"

	local := &PodInfo{}
	_ = &local.Name             // want "cannot take address of field of immutable struct PodInfo"
	fn := local.Nested.SetLabel // want "cannot take address of field of immutable struct PodInfo"
	_ = fn
	local.SetTag("bad") // want "cannot take address of field of immutable struct PodInfo"
	_ = local.Arr[:]    // want "cannot slice array field of immutable struct PodInfo"
}
