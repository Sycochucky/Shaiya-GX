//go:build integration

package world

import (
	"sync"
	"testing"
	"time"

	"github.com/Spelunkern/Shaiya-GX/internal/proto"
	"github.com/Spelunkern/Shaiya-GX/server/internal/db"
	"github.com/Spelunkern/Shaiya-GX/server/internal/logx"
	"github.com/Spelunkern/Shaiya-GX/server/internal/packet"
)

func TestPrivateInstancePortalEntry(t *testing.T) {
	logger, err := logx.New("gx_instance_entry_test")
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	oldShards, oldGrids, oldConfig, oldWeather := realm.shards, realm.grids, mapConfig, weatherStarted
	realm.shards, realm.grids = map[uint16]*mapShard{}, map[uint16]mapGrid{}
	t.Cleanup(func() {
		realm.shards, realm.grids, mapConfig, weatherStarted = oldShards, oldGrids, oldConfig, oldWeather
	})
	if err := loadMapProperties(logger); err != nil {
		t.Fatal(err)
	}
	if err := LoadSvmaps(logger); err != nil {
		t.Fatal(err)
	}

	type entrant struct {
		session *Session
		packets <-chan []byte
	}
	newEntrant := func(t *testing.T, name string, source uint16, portal MapPortal) entrant {
		t.Helper()
		account := testAccount(t)
		id, err := db.CreateCharacter(account, db.NewCharacter{Name: name, HP: 100, MP: 100, SP: 100})
		if err != nil {
			t.Fatal(err)
		}
		ch, err := db.CharacterByID(id)
		if err != nil {
			t.Fatal(err)
		}
		ch.Level, ch.CurrentHP, ch.MapID = 60, 100, source
		ch.PosX, ch.PosY, ch.PosZ = portal.PosX, portal.PosY, portal.PosZ
		if err := db.SaveCharacter(&ch); err != nil {
			t.Fatal(err)
		}
		s, packets := gmWireSession(t, ch, false)
		s.player = RegisterPlayer(ch, nil, false, FactionLight, s.out, s.logger, s)
		t.Cleanup(s.player.Unregister)
		return entrant{s, packets}
	}
	request := func(e entrant, index uint8) {
		e.session.dispatch(packet.CharacterEnteredPortal, proto.PortalRequestPacket(index))
	}
	refused := func(t *testing.T, e entrant, index, code uint8) {
		t.Helper()
		result, err := proto.DecodePortalResult(waitWorldPacket(t, e.packets, proto.CharacterEnteredPortal))
		if err != nil || result.Index != index || result.Code != code {
			t.Fatalf("portal refusal = %+v, %v, want index %d code %d", result, err, index, code)
		}
	}
	arrived := func(t *testing.T, e entrant, mapID uint16) uint16 {
		t.Helper()
		position, err := proto.DecodeMapPosition(waitWorldPacket(t, e.packets, proto.CharacterMapTeleport))
		if err != nil || position.MapID != mapID {
			t.Fatalf("map reply = %+v, %v, want real map %d", position, err, mapID)
		}
		ch := e.session.char
		if !isInstanceZone(ch.MapID) || realMap(ch.MapID) != mapID || e.session.player.MapID() != ch.MapID {
			t.Fatalf("character and registry map = %d/%d, want a private instance of %d", ch.MapID, e.session.player.MapID(), mapID)
		}
		saved, err := db.CharacterByID(ch.ID)
		if err != nil || saved.MapID != mapID {
			t.Fatalf("saved map = %d, %v, want real map %d", saved.MapID, err, mapID)
		}
		return ch.MapID
	}
	destroyAfter := func(t *testing.T, mapID uint16, owners ...uint32) {
		t.Cleanup(func() {
			for _, zone := range instanceZones(mapID) {
				for _, owner := range owners {
					if instanceOwnerOf(zone) == owner {
						destroyInstance(zone)
					}
				}
			}
		})
	}

	t.Run("guild houses", func(t *testing.T) {
		const source, house = 53, 51
		const firstGuild, secondGuild = 990754, 990755
		destroyAfter(t, house, firstGuild, secondGuild)
		// The stock house rune supplies a known valid landing point. The
		// configured portal lives only in this disposable World fixture.
		portal := MapPortal{Index: 240, TargetMapID: house, MaxLevel: 80,
			PosX: 50.43, PosY: 7.09, PosZ: 86.57, TargetX: 491.49, TargetY: 41.84, TargetZ: 326.29}
		sh := shard(source)
		original := sh.entities.Portals
		sh.entities.Portals = []MapPortal{portal}
		t.Cleanup(func() { sh.entities.Portals = original })
		first := newEntrant(t, "GateHouseA", source, portal)
		second := newEntrant(t, "GateHouseB", source, portal)
		other := newEntrant(t, "GateHouseC", source, portal)

		setGuild := func(id uint32, entrants ...entrant) *guild {
			g := &guild{ID: id, Country: FactionLight, Rank: 31, members: map[uint32]*guildMember{}}
			for _, e := range entrants {
				ch := e.session.char
				guildOfChar[ch.ID] = g
				g.members[ch.ID] = &guildMember{CharID: ch.ID, player: e.session.player}
				t.Cleanup(func() { delete(guildOfChar, ch.ID) })
			}
			return g
		}
		g := setGuild(firstGuild, first, second)
		request(other, portal.Index)
		refused(t, other, portal.Index, portalHouseNotBought)
		request(first, portal.Index)
		refused(t, first, portal.Index, portalHouseNotBought)
		g.BuyHouse, g.UseHouse = 1, 2
		request(first, portal.Index)
		refused(t, first, portal.Index, portalHouseSuspended)
		if first.session.char.MapID != source || other.session.char.MapID != source || len(instanceZones(house)) != 0 {
			t.Fatal("refused entrants moved or created a house instance")
		}

		g.UseHouse = 1
		request(first, portal.Index)
		zone := arrived(t, first, house)
		// A movement packet can also enter the configured portal.
		if err := second.session.initPlayerMovement(time.Now()); err != nil {
			t.Fatal(err)
		}
		ch := second.session.char
		move := proto.MovePacket(0, 0, ch.PosX, ch.PosY, ch.PosZ)
		second.session.dispatch(packet.CharacterMove, move)
		if arrived(t, second, house) != zone || instanceOwnerOf(zone) != firstGuild {
			t.Fatal("guildmates did not share their guild's instance")
		}
		otherGuild := setGuild(secondGuild, other)
		otherGuild.BuyHouse, otherGuild.UseHouse = 1, 1
		// Gatekeepers and runes share the same virtual guild destination.
		if !other.session.applyTeleport(house, portal.TargetX, portal.TargetY, portal.TargetZ, "gatekeeper") {
			t.Fatal("guild member's gatekeeper travel failed")
		}
		otherZone := arrived(t, other, house)
		if otherZone == zone || instanceOwnerOf(otherZone) != secondGuild || len(PlayersOnMap(zone)) != 2 || len(PlayersOnMap(otherZone)) != 1 {
			t.Fatal("separate guilds did not get isolated instance populations")
		}
	})

	t.Run("concurrent party admission", func(t *testing.T) {
		const dungeon = 64 // Caelum Sacra
		const partyID = 990756
		destroyAfter(t, dungeon, partyID)
		z := mapConfig.Zones[dungeon]
		z.CreateMinUser, z.EnterMaxUser, z.Schedule = 1, 2, nil
		mapConfig.Zones[dungeon] = z
		var source uint16
		var portal MapPortal
		for mapID := range mapConfig.Zones {
			if mapID == dungeon {
				continue
			}
			for _, p := range EntitiesOnMap(mapID).Portals {
				if p.TargetMapID == dungeon && p.IsOpen() && p.AllowsFaction(FactionLight) && p.AllowsLevel(60) {
					source, portal = mapID, p
					break
				}
			}
			if source != 0 {
				break
			}
		}
		if source == 0 {
			t.Fatal("no stock portal to Caelum Sacra")
		}
		t.Logf("stock portal %d from map %d to Caelum Sacra", portal.Index, source)
		entrants := []entrant{
			newEntrant(t, "GatePartyA", source, portal),
			newEntrant(t, "GatePartyB", source, portal),
			newEntrant(t, "GatePartyC", source, portal),
		}
		request(entrants[0], portal.Index)
		refused(t, entrants[0], portal.Index, portalNoParty)
		pt := &party{id: partyID}
		for _, e := range entrants {
			p := e.session.player
			pt.members = append(pt.members, p)
			p.party = pt
		}
		t.Cleanup(func() {
			for _, e := range entrants {
				e.session.player.party = nil
			}
		})
		start := make(chan struct{})
		var group sync.WaitGroup
		for _, e := range entrants {
			group.Go(func() {
				<-start
				request(e, portal.Index)
			})
		}
		close(start)
		group.Wait()

		zone, ok := findInstance(dungeon, partyID)
		if !ok || len(instanceZones(dungeon)) != 1 || len(PlayersOnMap(zone)) != 2 {
			t.Fatalf("party admission produced zones %v with %d players in %d", instanceZones(dungeon), len(PlayersOnMap(zone)), zone)
		}
		for _, e := range entrants {
			if e.session.char.MapID == source {
				refused(t, e, portal.Index, portalPartyFull)
			} else if arrived(t, e, dungeon) != zone {
				t.Fatal("party members landed in different instances")
			}
		}
		TickInstances(time.Now().Add(z.Expire), testLog{t})
		if _, ok := findInstance(dungeon, partyID); !ok {
			t.Fatal("expiry removed an occupied instance")
		}
	})
}
