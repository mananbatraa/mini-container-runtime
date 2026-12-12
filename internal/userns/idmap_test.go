package userns

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestParseIDMap(t *testing.T) {
	m, err := ParseIDMap("0:100000:65536")
	if err != nil || m != (IDMap{0, 100000, 65536}) {
		t.Fatalf("got %+v, %v", m, err)
	}
	if m.String() != "0:100000:65536" {
		t.Errorf("String() = %q", m.String())
	}
	for _, bad := range []string{"", "0:1", "0:1:2:3", "a:1:2", "-1:1:2", "0:1:4294967296", "0: 1:2"} {
		if _, err := ParseIDMap(bad); err == nil {
			t.Errorf("ParseIDMap(%q) succeeded", bad)
		}
	}
}

func TestValidate(t *testing.T) {
	one := func(c, h, n uint32) []IDMap { return []IDMap{{c, h, n}} }
	ok := []Config{
		{},
		{UIDs: one(0, 100000, 65536), GIDs: one(0, 100000, 65536)},
		{UIDs: []IDMap{{0, 100000, 1}, {1, 200001, 999}}, GIDs: one(0, 5, 10)},
		{UIDs: one(0, math.MaxUint32-10, 10), GIDs: one(0, 1, 1)},
	}
	for i, c := range ok {
		if err := c.Validate(); err != nil {
			t.Errorf("ok[%d]: %v", i, err)
		}
	}
	bad := map[string]Config{
		"gids only":           {GIDs: one(0, 1, 1)},
		"uids only":           {UIDs: one(0, 1, 1)},
		"zero size":           {UIDs: one(0, 1, 0), GIDs: one(0, 1, 1)},
		"no root uid":         {UIDs: one(1, 100000, 10), GIDs: one(0, 1, 1)},
		"no root gid":         {UIDs: one(0, 1, 1), GIDs: one(5, 1, 1)},
		"overlap inside":      {UIDs: []IDMap{{0, 100, 10}, {5, 500, 10}}, GIDs: one(0, 1, 1)},
		"overlap on host":     {UIDs: []IDMap{{0, 100, 10}, {20, 105, 10}}, GIDs: one(0, 1, 1)},
		"host past -1":        {UIDs: one(0, math.MaxUint32-5, 10), GIDs: one(0, 1, 1)},
		"container past -1":   {UIDs: []IDMap{{0, 1, 1}, {math.MaxUint32 - 1, 10, 5}}, GIDs: one(0, 1, 1)},
		"includes (uid_t)-1":  {UIDs: one(0, math.MaxUint32-9, 10), GIDs: one(0, 1, 1)},
		"too many gid ranges": {UIDs: one(0, 1, 1), GIDs: manyMaps(maxLines + 1)},
	}
	for name, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: Validate accepted %+v", name, c)
		}
	}
}

func manyMaps(n int) []IDMap {
	out := make([]IDMap, n)
	for i := range out {
		out[i] = IDMap{ContainerID: uint32(i), HostID: uint32(1000 + i), Size: 1}
	}
	return out
}

func TestTranslate(t *testing.T) {
	maps := []IDMap{{0, 100000, 1000}, {1000, 500000, 10}}
	cases := []struct {
		id, host uint32
		ok       bool
	}{{0, 100000, true}, {999, 100999, true}, {1000, 500000, true}, {1009, 500009, true}, {1010, 0, false}}
	for _, c := range cases {
		got, ok := ToHost(maps, c.id)
		if got != c.host || ok != c.ok {
			t.Errorf("ToHost(%d) = %d, %v", c.id, got, ok)
		}
		if c.ok {
			back, ok := ToContainer(maps, got)
			if !ok || back != c.id {
				t.Errorf("ToContainer(%d) = %d, %v", got, back, ok)
			}
		}
	}
	if _, ok := ToContainer(maps, 0); ok {
		t.Error("host root must not map into the container")
	}
	c := Config{UIDs: maps, GIDs: []IDMap{{0, 7, 1}}}
	if uid, gid := c.Root(); uid != 100000 || gid != 7 {
		t.Errorf("Root() = %d, %d", uid, gid)
	}
}

func TestFileContent(t *testing.T) {
	got := FileContent([]IDMap{{0, 100000, 1}, {1, 200000, 65535}})
	if got != "0 100000 1\n1 200000 65535\n" {
		t.Errorf("FileContent = %q", got)
	}
}

func TestAutoPicksFreeBlocks(t *testing.T) {
	block := func(host uint32) Config {
		m := []IDMap{{0, host, 65536}}
		return Config{UIDs: m, GIDs: m}
	}
	c, err := Auto(AutoBase, AutoSize, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := block(AutoBase)
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("first block = %+v", c)
	}
	// Containers without a user namespace use no range.
	existing := []Config{{}, block(AutoBase), {}}
	if c, _ = Auto(AutoBase, AutoSize, existing); c.UIDs[0].HostID != AutoBase+65536 {
		t.Errorf("second block at %d", c.UIDs[0].HostID)
	}
	// A gap left by a removed container is reused, lowest first.
	existing = []Config{block(AutoBase + 2*65536), block(AutoBase)}
	if c, _ = Auto(AutoBase, AutoSize, existing); c.UIDs[0].HostID != AutoBase+65536 {
		t.Errorf("gap not reused: %d", c.UIDs[0].HostID)
	}
	// A gap too small is skipped; an explicit map's gid range counts too.
	odd := Config{UIDs: []IDMap{{0, AutoBase + 100, 10}}, GIDs: []IDMap{{0, AutoBase + 60000, 10}}}
	if c, _ = Auto(AutoBase, AutoSize, []Config{odd}); c.UIDs[0].HostID != AutoBase+60010 {
		t.Errorf("block overlaps an explicit map: %d", c.UIDs[0].HostID)
	}
	// Ranges below the base don't matter.
	if c, _ = Auto(AutoBase, AutoSize, []Config{block(100000)}); c.UIDs[0].HostID != AutoBase {
		t.Errorf("range below base moved the block: %d", c.UIDs[0].HostID)
	}
	if err := c.Validate(); err != nil {
		t.Errorf("auto config invalid: %v", err)
	}
	// Running out of ids is an error, not a wrap-around.
	if _, err := Auto(math.MaxUint32-65536, AutoSize, []Config{block(math.MaxUint32 - 65536)}); err == nil ||
		!strings.Contains(err.Error(), "no free block") {
		t.Errorf("exhausted space: %v", err)
	}
	if _, err := Auto(0, AutoSize, nil); err == nil {
		t.Error("base 0 would map host root")
	}
	if _, err := Auto(AutoBase, 0, nil); err == nil {
		t.Error("size 0 accepted")
	}
}
