package world

import (
	"net"
	"testing"
	"time"

	"github.com/Spelunkern/Shaiya-GX/internal/proto"
	"github.com/Spelunkern/Shaiya-GX/server/internal/db"
)

func testBotWire(t *testing.T) *botWire {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	link, err := openBotWire(listener)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.close)
	return link
}

func TestWorldBotsNativeTrafficAndIsolation(t *testing.T) {
	link := testBotWire(t)
	ch := db.Character{ID: 701, MapID: 7, CurrentHP: 9000}
	s1, p1 := gmWireSession(t, ch, true)
	ch.ID++
	s2, p2 := gmWireSession(t, ch, false)
	v1 := &ConnectedPlayer{CharacterID: 701, mapID: 7, out: s1.out}
	v2 := &ConnectedPlayer{CharacterID: 702, mapID: 7, out: s2.out}
	a := &worldBotArena{bots: []worldBot{
		{wire: link, char: db.Character{ID: 0x60000001, MapID: 7, CurrentHP: botHealth}},
		{faction: 1, char: db.Character{ID: 0x60000002, CurrentHP: 1}},
		{char: db.Character{ID: 0x60000003, CurrentHP: 1200}},
	}, visible: map[*ConnectedPlayer]*botObserver{v1: {visible: []bool{true, true, true}}, v2: {visible: []bool{true, true, true}}}}
	expect := func(op proto.Opcode) {
		t.Helper()
		a.flush()
		for _, observer := range []<-chan []byte{p1, p2} {
			select {
			case body := <-observer:
				if got := proto.Op(body); got != op {
					t.Fatalf("got %x, expected %x", got, op)
				}
			case <-time.After(time.Second):
				t.Fatalf("missing %x", op)
			}
		}
	}
	now := time.Now()
	a.applyRequest(0, proto.MovePacket(1, 32, 5, 2, 6), -1, now)
	expect(proto.CharacterMove)
	a.applyRequest(0, proto.UserAttackPacket(v2.CharacterID), 1, now)
	if a.bots[1].char.CurrentHP != 1 {
		t.Fatal("real player target ID matched synthetic opponent")
	}
	a.applyRequest(0, proto.UserAttackPacket(a.bots[1].char.ID), 1, now)
	expect(proto.CharacterUserAutoAttack)
	expect(proto.CharacterDeath)
	a.advance(1, now.Add(4*time.Second))
	expect(proto.CharacterReviveInit)
	expect(proto.CharacterResurrect)
	expect(proto.CharacterReviveHitpoints)
	if a.bots[1].char.CurrentHP != botHealth {
		t.Fatal("bot did not revive")
	}
	a.bots[0].skills = []*db.SkillDef{{SkillID: 14, SkillLevel: 1, TypeEffect: typeEffectHeal}}
	a.applyRequest(0, proto.UseSkillPacket(0, a.bots[2].char.ID, true), 2, now)
	expect(proto.SkillUseNoTarget)
	if a.bots[2].char.CurrentHP <= 1200 || s2.char.CurrentHP != 9000 {
		t.Fatal("heal affected the wrong character")
	}
}

func TestWorldBotsFightAtBowRange(t *testing.T) {
	defs := db.MustDefs()
	archer := worldBot{wire: testBotWire(t), char: db.Character{
		ID: 101, Class: 3, Race: 1, Level: defs.LevelCap, CurrentHP: botHealth,
	}}
	if err := archer.equip(defs, newBotEquipment(defs)); err != nil {
		t.Fatal(err)
	}
	archer.skills = nil
	weapon, ok := equippedWeaponCombat(archer.items)
	if !ok || weapon.Range < 8 {
		t.Fatalf("expected an equipped bow weapon with at least eight units of reach: %+v", weapon)
	}
	a := &worldBotArena{bots: []worldBot{archer, {faction: 1, char: db.Character{ID: 102, PosX: 4, CurrentHP: botHealth}}}}
	now := time.Unix(100, 0)
	a.advance(0, now)
	if a.failed || a.bots[1].char.CurrentHP >= botHealth || a.bots[0].char.PosX != 0 {
		t.Fatal("the archer should fire from outside melee range without walking in first")
	}
	a.advance(0, now.Add(botTick))
	if x := a.bots[0].char.PosX; x >= 0 || x < -botHomeRange {
		t.Fatalf("the archer did not make room within its home area: x=%v", x)
	}
}

func TestWorldBotsHealMostWoundedAllyDuringLull(t *testing.T) {
	a := &worldBotArena{bots: []worldBot{
		{wire: testBotWire(t), target: -1, char: db.Character{ID: 211, CurrentHP: botHealth}, skills: []*db.SkillDef{{SkillID: 14, SkillLevel: 1, TypeEffect: typeEffectHeal}}},
		{faction: 1, char: db.Character{ID: 212}},
		{char: db.Character{ID: 213, PosX: 1, CurrentHP: 9000}},
		{faction: 1, char: db.Character{ID: 214}},
		{char: db.Character{ID: 215, PosX: 3, CurrentHP: 2000}},
		{faction: 1, char: db.Character{ID: 216}},
		{char: db.Character{ID: 217, PosX: 20, CurrentHP: 1000}},
	}}
	a.advance(0, time.Unix(100, 0))
	if a.failed || a.bots[2].char.CurrentHP != 9000 || a.bots[4].char.CurrentHP != 2900 || a.bots[6].char.CurrentHP != 1000 {
		t.Fatalf("healing missed the most wounded ally in reach: %d, %d, %d", a.bots[2].char.CurrentHP, a.bots[4].char.CurrentHP, a.bots[6].char.CurrentHP)
	}
}

func TestWorldBotsRespectSkillReuse(t *testing.T) {
	ch := db.Character{ID: 310, MapID: 7}
	s, packets := gmWireSession(t, ch, false)
	viewer := &ConnectedPlayer{CharacterID: ch.ID, mapID: ch.MapID, out: s.out}
	a := &worldBotArena{
		bots: []worldBot{
			{wire: testBotWire(t), char: db.Character{ID: 311, MapID: ch.MapID, CurrentHP: botHealth}, skills: []*db.SkillDef{{SkillID: 1, SkillLevel: 1, TypeEffect: typeEffectAttack, ResetTimeSeconds: 12}}},
			{faction: 1, char: db.Character{ID: 312, MapID: ch.MapID, PosX: 1, CurrentHP: botHealth}},
		},
		visible: map[*ConnectedPlayer]*botObserver{viewer: {visible: []bool{true, true}}},
	}
	start := time.Unix(100, 0)
	for _, step := range []struct {
		after time.Duration
		want  proto.Opcode
	}{
		{0, proto.SkillUseNoTarget},
		{2 * time.Second, proto.CharacterUserAutoAttack},
		{12 * time.Second, proto.SkillUseNoTarget},
	} {
		a.advance(0, start.Add(step.after))
		a.flush()
		select {
		case body := <-packets:
			if got := proto.Op(body); got != step.want {
				t.Fatalf("at %v, got opcode %x, want %x", step.after, got, step.want)
			}
		case <-time.After(time.Second):
			t.Fatalf("no attack at %v", step.after)
		}
	}
}
