package trie

import (
	"strings"
	"unicode/utf8"
	"unsafe"
)

const (
	wildChar byte = '*'
)

// Node is a compressed radix trie node supporting exact path matching and
// trailing wildcard ('*') fallback matching.
type Node[T any] struct {
	prefix   string
	val      T
	indices  []byte
	children []*Node[T]
	set      bool
	wild     bool
}

func indexByte(indices []byte, b byte) int {
	for i := 0; i < len(indices); i++ {
		if indices[i] == b {
			return i
		}
	}
	return -1
}

func commonPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// runesToTempBytes encodes key as UTF-8 into stackBuf if it fits, avoiding heap
// allocation for typical URL paths.
func runesToTempBytes(key []rune, stackBuf []byte) []byte {
	// Fast path: check if key fits comfortably in stackBuf.
	if len(key)*utf8.UTFMax <= len(stackBuf) {
		n := 0
		for _, r := range key {
			if r < utf8.RuneSelf {
				stackBuf[n] = byte(r)
				n++
			} else {
				n += utf8.EncodeRune(stackBuf[n:], r)
			}
		}
		return stackBuf[:n]
	}

	buf := make([]byte, 0, len(key))
	for _, r := range key {
		buf = utf8.AppendRune(buf, r)
	}
	return buf
}

func (n *Node[T]) Get(key []rune) T {
	if len(key) == 0 {
		if n.set {
			return n.val
		}
		var zero T
		return zero
	}

	var stackBuf [256]byte
	b := runesToTempBytes(key, stackBuf[:])
	// Safe: GetString only reads s and never retains a reference to it.
	s := unsafe.String(unsafe.SliceData(b), len(b))
	return n.GetString(s)
}

// GetString looks up key without allocating.
func (n *Node[T]) GetString(key string) T {
	var wild *Node[T]
	var defaultValue T

	current := n
	pos := 0
	keyLen := len(key)

	for pos < keyLen {
		if current.wild {
			wild = current
		}

		idx := indexByte(current.indices, key[pos])
		if idx < 0 {
			if wild != nil && wild.set {
				return wild.val
			}
			return defaultValue
		}

		child := current.children[idx]
		edge := child.prefix
		edgeLen := len(edge)
		if keyLen-pos < edgeLen || key[pos:pos+edgeLen] != edge {
			if wild != nil && wild.set {
				return wild.val
			}
			return defaultValue
		}

		current = child
		pos += edgeLen
	}

	if !current.set {
		// current only exists because longer keys split here, so key itself was
		// never inserted and the enclosing wildcard still applies.
		if wild != nil && wild.set {
			return wild.val
		}
		return defaultValue
	}

	return current.val
}

func (n *Node[T]) Put(key []rune, val T) {
	if len(key) == 0 {
		n.val = val
		n.set = true
		return
	}

	var stackBuf [256]byte
	b := runesToTempBytes(key, stackBuf[:])
	// Safe: PutString clones any suffix retained in a new node.
	s := unsafe.String(unsafe.SliceData(b), len(b))
	n.PutString(s, val)
}

// PutString inserts or updates val at key.
func (n *Node[T]) PutString(key string, val T) {
	isWild := false
	if wi := strings.IndexByte(key, wildChar); wi >= 0 {
		key = key[:wi]
		isWild = true
	}

	current := n
	pos := 0

	for pos < len(key) {
		idx := indexByte(current.indices, key[pos])
		if idx < 0 {
			suffix := strings.Clone(key[pos:])
			child := &Node[T]{
				prefix: suffix,
				val:    val,
				set:    true,
				wild:   isWild,
			}
			current.indices = append(current.indices, suffix[0])
			current.children = append(current.children, child)
			return
		}

		child := current.children[idx]
		edge := child.prefix
		lcp := commonPrefixLen(edge, key[pos:])
		if lcp < len(edge) {
			split := &Node[T]{
				prefix:   edge[:lcp],
				indices:  []byte{edge[lcp]},
				children: []*Node[T]{child},
			}
			child.prefix = edge[lcp:]
			current.children[idx] = split
			child = split
		}

		current = child
		pos += lcp
	}

	current.val = val
	current.set = true
	if isWild {
		current.wild = true
	}
}

func (n *Node[T]) Del(key []rune) {
	if len(key) == 0 {
		var zero T
		n.val = zero
		n.set = false
		n.wild = false
		return
	}

	var stackBuf [256]byte
	b := runesToTempBytes(key, stackBuf[:])
	s := unsafe.String(unsafe.SliceData(b), len(b))
	n.DelString(s)
}

// DelString deletes the value at key if present and prunes/merges unused nodes.
func (n *Node[T]) DelString(key string) {
	isWild := false
	if wi := strings.IndexByte(key, wildChar); wi >= 0 {
		key = key[:wi]
		isWild = true
	}

	type step struct {
		parent *Node[T]
		idx    int
	}
	var stackSteps [16]step
	path := stackSteps[:0]

	current := n
	pos := 0

	for pos < len(key) {
		idx := indexByte(current.indices, key[pos])
		if idx < 0 {
			return
		}
		child := current.children[idx]
		edge := child.prefix
		if len(key)-pos < len(edge) || key[pos:pos+len(edge)] != edge {
			return
		}
		path = append(path, step{parent: current, idx: idx})
		current = child
		pos += len(edge)
	}

	if isWild && !current.wild {
		return
	}

	var zero T
	current.val = zero
	current.set = false
	current.wild = false

	for i := len(path) - 1; i >= 0; i-- {
		parent := path[i].parent
		idx := path[i].idx
		node := parent.children[idx]

		if node.set || node.wild {
			return
		}

		switch len(node.children) {
		case 0:
			last := len(parent.children) - 1
			parent.indices[idx] = parent.indices[last]
			parent.indices = parent.indices[:last]
			parent.children[idx] = parent.children[last]
			parent.children[last] = nil
			parent.children = parent.children[:last]
		case 1:
			only := node.children[0]
			only.prefix = node.prefix + only.prefix
			parent.children[idx] = only
			return
		default:
			return
		}
	}
}

// Clone returns a deep copy of the trie rooted at n, suitable for copy-on-write
// snapshots.
func (n *Node[T]) Clone() *Node[T] {
	if n == nil {
		return nil
	}
	c := &Node[T]{
		prefix: n.prefix,
		val:    n.val,
		set:    n.set,
		wild:   n.wild,
	}
	if len(n.children) > 0 {
		c.indices = make([]byte, len(n.indices))
		copy(c.indices, n.indices)
		c.children = make([]*Node[T], len(n.children))
		for i, ch := range n.children {
			c.children[i] = ch.Clone()
		}
	}
	return c
}

func (n *Node[T]) Size() int {
	return len(n.children)
}

func New[T any]() *Node[T] {
	return &Node[T]{}
}
