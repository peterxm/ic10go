// GameApi wraps the Stationeers types the testbench needs. Everything runs on
// the Unity main thread (BenchCommands is called from TestbenchPlugin.Update).
//
// Public API confirmed against Assembly-CSharp.dll (game 0.2.x):
//   ProgrammableChip.Execute(int runCount)          - one tick's worth of steps
//   ProgrammableChip.ReadMemory(int address)->double
//   ProgrammableChip.WriteMemory(int,double) / ClearMemory() / GetStackSize()
//   ProgrammableChip.SetSourceCode(string) / GetSourceCode() / Reset()
//   ProgrammableChip.SendUpdate()                   - client-mode source relay
//   ProgrammableChip.GetErrorCode() / CompilationError / ErrorLineNumberString
//   ProgrammableChip.LineNumber (double)
//   ICircuitHolder.GetLogicableFromIndex(int, int) / GetLogicableFromId(int) / GetLogicBindings()
//   ILogicable.SetLogicValue(LogicType,double) / GetLogicValue(LogicType)
//   ILogicable.GetLogicValue(LogicSlotType,int slotId)
//   ISlotWriteable.SetLogicValue(LogicSlotType,int,double) / CanLogicWrite(LogicSlotType,int)
//   IConnected.GetNetwork(int) / CableNetwork.GetLogicValue(LogicType)
//   CircuitHolders.AllCircuitHolders (List<ICircuitHolder>)
//   WorldManager.IsGamePaused / SetGamePause / CurrentWorldName
//   GameManager.GameState / RunSimulation / GetGameVersion
//
// Run `go run ./tools/dumpgameapi -check` after a game update to re-check them.

using System;
using System.Collections.Generic;
using System.IO;
using System.Reflection;
using System.Security.Cryptography;
using System.Text;
using Assets.Scripts;
using Assets.Scripts.Networking;
using Assets.Scripts.Networks;
using Assets.Scripts.Objects;
using Assets.Scripts.Objects.Electrical;
using Assets.Scripts.Objects.Entities;
using Assets.Scripts.Objects.Items;
using Assets.Scripts.Objects.Motherboards;
using Assets.Scripts.Objects.Pipes;
using Assets.Scripts.Serialization;
using Assets.Scripts.UI;
using Newtonsoft.Json.Linq;
using UnityEngine;

namespace Ic10Go.Testbench
{
    /// <summary>A protocol error that maps to a stable `error.code`.</summary>
    internal sealed class BenchError : Exception
    {
        public readonly string Code;
        public BenchError(string code, string message) : base(message) { Code = code; }
    }

    /// <summary>A chip that can be targeted by the protocol.</summary>
    internal sealed class ChipHandle
    {
        public int Index;
        public string Name;
        public string Prefab;
        public long ReferenceId;
        public ICircuitHolder Holder;
        public ProgrammableChip Chip; // null when the holder is not a ProgrammableChip

        public JObject ToJson()
        {
            var o = new JObject
            {
                ["id"] = ReferenceId,
                ["index"] = Index,
                ["name"] = Name,
            };
            if (!string.IsNullOrEmpty(Prefab)) o["prefab"] = Prefab;
            o["programmable"] = Chip != null;
            if (Chip != null)
            {
                try { o["chipPrefab"] = Chip.PrefabName; } catch { }
                try { o["line"] = GameApi.Num(Chip.LineNumber); } catch { }
                try { o["lines"] = GameApi.LineCount(GameApi.SourceOf(Chip)); } catch { }
                // Stable across restarts, unlike the ReferenceId: lets a client
                // match a local program to the in-game chip running it.
                try { o["fp"] = GameApi.Fingerprint(GameApi.SourceOf(Chip)); } catch { }
            }
            // World position of the host, so a client can tell you which one to
            // go look at. Present whenever the holder is a placed Thing.
            var loc = GameApi.LocationOf(Holder);
            if (loc != null) o["pos"] = loc;
            // Powered state: an unpowered host reports an empty program, which
            // otherwise looks like "can't download the code".
            if (Holder is Thing host)
            {
                try { o["powered"] = host.Powered; } catch { }
                try { o["power"] = Math.Round((double)host.PoweredValue, 2); } catch { }
            }
            return o;
        }
    }

    internal static class GameApi
    {
        private const BindingFlags Priv = BindingFlags.Instance | BindingFlags.NonPublic;

        private static readonly FieldInfo FRegs = typeof(ProgrammableChip).GetField("_Registers", Priv);
        private static readonly FieldInfo FStack = typeof(ProgrammableChip).GetField("_Stack", Priv);
        private static readonly FieldInfo FSp = typeof(ProgrammableChip).GetField("_StackPointerIndex", Priv);
        private static readonly FieldInfo FRa = typeof(ProgrammableChip).GetField("_ReturnAddressIndex", Priv);
        private static readonly FieldInfo FExec = typeof(ProgrammableChip).GetField("_executeIndex", Priv);
        private static readonly FieldInfo FCustomName = typeof(Thing).GetField("_customName", Priv);
        private static readonly Dictionary<Type, PropertyInfo[]> ChipPropCache = new Dictionary<Type, PropertyInfo[]>();

        /// <summary>
        /// Resolves the running ProgrammableChip behind a holder:
        ///  * the holder is itself a chip;
        ///  * a `ProgrammableChip` property (CircuitHousing);
        ///  * a chip slot — `ChipSlot` on suits, `_ProgrammableChipSlot` on
        ///    housings, or any `Slot` property whose occupant is a chip.
        /// </summary>
        private static ProgrammableChip ChipOf(ICircuitHolder h)
        {
            if (h is ProgrammableChip pc) return pc;
            var type = h.GetType();
            foreach (var prop in ChipProperties(type))
            {
                object value;
                try { value = prop.GetValue(h); } catch { continue; }
                if (value == null) continue;
                if (value is ProgrammableChip direct) return direct;
                var chip = ChipFromSlot(value);
                if (chip != null) return chip;
            }
            return null;
        }

        private static PropertyInfo[] ChipProperties(Type type)
        {
            PropertyInfo[] cached;
            if (ChipPropCache.TryGetValue(type, out cached)) return cached;

            const BindingFlags all = BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic;
            var list = new List<PropertyInfo>();
            var direct = type.GetProperty("ProgrammableChip", all);
            if (direct != null && direct.CanRead) list.Add(direct);
            foreach (var name in new[] { "ChipSlot", "_ProgrammableChipSlot" })
            {
                var p = type.GetProperty(name, all);
                if (p != null && p.CanRead && !list.Contains(p)) list.Add(p);
            }
            foreach (var p in type.GetProperties(BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic))
            {
                if (!p.CanRead || list.Contains(p)) continue;
                if (IsSlotType(p.PropertyType)) list.Add(p);
            }
            cached = list.ToArray();
            ChipPropCache[type] = cached;
            return cached;
        }

        private static bool IsSlotType(Type t)
        {
            return t != null && (t.FullName == "Assets.Scripts.Objects.Slot" || t.Name == "Slot");
        }

        private static ProgrammableChip ChipFromSlot(object slot)
        {
            if (slot == null) return null;
            var t = slot.GetType();

            // Prefer the Occupant property: Slot.Get() is ambiguous.
            try
            {
                var occ = t.GetProperty("Occupant", BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
                if (occ != null && occ.CanRead)
                {
                    var v = occ.GetValue(slot);
                    if (v is ProgrammableChip pc) return pc;
                }
            }
            catch { }

            // Fall back to a parameterless Get().
            try
            {
                foreach (var m in t.GetMethods(BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic))
                {
                    if (m.Name != "Get" || m.GetParameters().Length != 0 || m.ReturnType == typeof(void)) continue;
                    var v = m.Invoke(slot, null);
                    if (v is ProgrammableChip pc) return pc;
                }
            }
            catch { }
            return null;
        }

        public const int Ports = 6;

        // -- chips ------------------------------------------------------------

        public static List<ChipHandle> ListChips()
        {
            var result = new List<ChipHandle>();
            List<ICircuitHolder> holders;
            try { holders = CircuitHolders.AllCircuitHolders.ToList(); }
            catch (Exception ex) { throw new BenchError("internal", "AllCircuitHolders: " + ex.Message); }
            if (holders == null) return result;

            for (int i = 0; i < holders.Count; i++)
            {
                var h = holders[i];
                if (h == null) continue;
                var thing = h as Thing;
                result.Add(new ChipHandle
                {
                    Index = i,
                    Holder = h,
                    Chip = ChipOf(h),
                    Name = NameOf(thing, i),
                    Prefab = thing?.PrefabName,
                    ReferenceId = thing != null ? thing.ReferenceId : 0,
                });
            }
            return result;
        }

        /// <summary>The display name of a Thing: custom name, then the name the game
        /// gave it, then the prefab. Empty when it has none. Used for HUD labels.</summary>
        public static string ThingName(Thing t)
        {
            if (t == null) return "";
            try
            {
                var custom = FCustomName?.GetValue(t) as string;
                if (!string.IsNullOrEmpty(custom)) return custom;
            }
            catch { }
            try { if (!string.IsNullOrEmpty(t.name)) return t.name; } catch { }
            try { if (!string.IsNullOrEmpty(t.PrefabName)) return t.PrefabName; } catch { }
            return "";
        }

        private static string NameOf(Thing t, int index)
        {
            if (t != null)
            {
                try
                {
                    var custom = FCustomName?.GetValue(t) as string;
                    if (!string.IsNullOrEmpty(custom)) return custom;
                }
                catch { }
                if (!string.IsNullOrEmpty(t.name)) return t.name;
                if (!string.IsNullOrEmpty(t.PrefabName)) return t.PrefabName;
            }
            return "chip#" + index;
        }

        /// <summary>Resolves a `{id|name|index}` selector against the live chips.</summary>
        public static ChipHandle Resolve(JToken target)
        {
            var chips = ListChips();
            if (chips.Count == 0) throw new BenchError("no-chip", "no programmable chip is loaded; load the test-bench save first");

            if (target == null || target.Type == JTokenType.Null)
            {
                // Prefer a holder with a running chip; fall back to the first.
                foreach (var c in chips) if (c.Chip != null) return c;
                return chips[0];
            }

            if (target.Type != JTokenType.Object)
                throw new BenchError("bad-request", "chip selector must be an object like {\"name\": \"...\"}");

            if (target["index"] != null)
            {
                int i = (int)target["index"];
                if (i < 0 || i >= chips.Count) throw new BenchError("no-chip", "chip index " + i + " out of range");
                return chips[i];
            }
            if (target["id"] != null)
            {
                long id = (long)target["id"];
                foreach (var c in chips) if (c.ReferenceId == id) return c;
                throw new BenchError("no-chip", "no chip with ReferenceId " + id);
            }
            if (target["name"] != null)
            {
                string name = (string)target["name"];
                foreach (var c in chips)
                {
                    if (string.Equals(c.Name, name, StringComparison.OrdinalIgnoreCase)) return c;
                    if (string.Equals(c.Prefab, name, StringComparison.OrdinalIgnoreCase)) return c;
                }
                throw new BenchError("no-chip", "no chip named \"" + name + "\"");
            }
            throw new BenchError("bad-request", "chip target must have index, id or name");
        }

        // -- source / push ----------------------------------------------------

        public static string SourceOf(ProgrammableChip chip)
        {
            try { return chip.GetSourceCode(); } catch { return ""; }
        }

        public static int LineCount(string code)
        {
            if (string.IsNullOrEmpty(code)) return 0;
            int n = 1;
            foreach (char c in code) if (c == '\n') n++;
            return n;
        }

        /// <summary>
        /// The host's world position and yaw (degrees), or null when the holder is
        /// not a placed object. Reported by chip.list so a client can tell the user
        /// where a chip physically is.
        /// </summary>
        public static JObject LocationOf(ICircuitHolder holder)
        {
            var thing = holder as Thing;
            if (thing == null) return null;
            try
            {
                var t = thing.transform;
                if (t == null) return null;
                var p = t.position;
                if (float.IsNaN(p.x) || float.IsNaN(p.y) || float.IsNaN(p.z)) return null;
                if (float.IsInfinity(p.x) || float.IsInfinity(p.y) || float.IsInfinity(p.z)) return null;
                return new JObject
                {
                    ["x"] = Math.Round(p.x, 2),
                    ["y"] = Math.Round(p.y, 2),
                    ["z"] = Math.Round(p.z, 2),
                    ["yaw"] = Math.Round(t.eulerAngles.y, 1),
                };
            }
            catch { return null; }
        }

        /// <summary>
        /// A short hash of a program's normalized source (CRLF -> LF, trailing
        /// whitespace trimmed). The Go client computes the same value so a local
        /// file can be matched to the chip running it, independent of the
        /// ReferenceId (which changes on restart).
        /// </summary>
        public static string Fingerprint(string code)
        {
            if (string.IsNullOrEmpty(code)) return "";
            string norm = code.Replace("\r\n", "\n").Replace('\r', '\n').TrimEnd();
            using (var sha = SHA1.Create())
            {
                byte[] hash = sha.ComputeHash(Encoding.UTF8.GetBytes(norm));
                var sb = new StringBuilder(8);
                for (int i = 0; i < 4; i++) sb.Append(hash[i].ToString("x2"));
                return sb.ToString();
            }
        }

        /// <summary>All players (Human instances). Used by the HUD's live player
        /// tracking and the `players` command.</summary>
        public static List<Human> AllPlayers()
        {
            var list = new List<Human>();
            try
            {
                var all = Human.AllHumans;
                if (all != null) foreach (var h in all) if (h != null) list.Add(h);
            }
            catch { }
            return list;
        }

        /// <summary>The player's Steam name from their brain, or fallbacks.</summary>
        private static string BrainName(Brain b)
        {
            string name = "";
            try { name = b.SteamName ?? ""; } catch { }
            if (string.IsNullOrEmpty(name)) { try { name = b.TrackableName ?? ""; } catch { } }
            if (string.IsNullOrEmpty(name)) { try { name = b.name ?? ""; } catch { } }
            return name;
        }

        /// <summary>Every player we can find a body for, online and offline, from
        /// Brain.PlayerBrains. A disconnected player may still have a human in the
        /// world, and a dead one a body bag; both are reported with a position so
        /// the HUD can point at them. Falls back to living Humans.</summary>
        public static List<JObject> PlayerRows()
        {
            var rows = new List<JObject>();
            Human me = null;
            Vector3 mePos = Vector3.zero;
            try { me = Human.LocalHuman; if (me != null) mePos = me.transform.position; } catch { }

            var brains = (Dictionary<ulong, Brain>)null;
            try { brains = Brain.PlayerBrains; } catch { }
            if (brains != null)
            {
                foreach (var b in brains.Values)
                {
                    if (b == null) continue;
                    var o = new JObject { ["name"] = BrainName(b) };
                    bool online = false;
                    try { online = b.IsOnline; } catch { }
                    o["online"] = online;

                    Human h = null;
                    try { h = b.ParentHuman; } catch { }
                    DynamicBodyBag bag = (h == null) ? BodyBagOf(b) : null;
                    Thing t = h != null ? (Thing)h : (Thing)bag;

                    o["self"] = (h != null && h == me);
                    o["body"] = (bag != null);
                    o["trackable"] = (t != null);
                    if (t != null) FillPosition(o, t, me, mePos);
                    rows.Add(o);
                }
            }

            if (rows.Count == 0)
            {
                foreach (var h in AllPlayers())
                {
                    var o = new JObject { ["name"] = "", ["online"] = true, ["self"] = (h == me), ["trackable"] = true };
                    try { o["name"] = h.DisplayName ?? ""; } catch { }
                    FillPosition(o, h, me, mePos);
                    rows.Add(o);
                }
            }

            // You, then alive-online, alive-offline (body still in the world),
            // body bags, then names with no entity at all; alphabetical within a
            // group, nearest first as a tie-break.
            rows.Sort((a, b) =>
            {
                int ra = PlayerRank(a), rb = PlayerRank(b);
                if (ra != rb) return ra.CompareTo(rb);
                int byName = string.Compare(
                    (string)a["name"] ?? "", (string)b["name"] ?? "",
                    StringComparison.OrdinalIgnoreCase);
                if (byName != 0) return byName;
                double ad = (double?)a["dist"] ?? double.MaxValue;
                double bd = (double?)b["dist"] ?? double.MaxValue;
                return ad.CompareTo(bd);
            });
            return rows;
        }

        /// <summary>Sort group for a player row: self(0), online(1), alive but
        /// offline(2), body bag(3), no entity(4).</summary>
        private static int PlayerRank(JObject o)
        {
            if ((bool?)o["self"] == true) return 0;
            if ((bool?)o["body"] == true) return 3;
            if ((bool?)o["online"] == true) return 1;
            if ((bool?)o["trackable"] == true) return 2;
            return 4;
        }

        /// <summary>Records pos/dist on a player row from a live entity's transform.</summary>
        private static void FillPosition(JObject o, Thing t, Human me, Vector3 mePos)
        {
            try
            {
                var p = t.transform.position;
                o["pos"] = new JObject
                {
                    ["x"] = Math.Round(p.x, 2),
                    ["y"] = Math.Round(p.y, 2),
                    ["z"] = Math.Round(p.z, 2),
                };
                if (me != null)
                {
                    float dx = p.x - mePos.x, dy = p.y - mePos.y, dz = p.z - mePos.z;
                    o["dist"] = Math.Round(Math.Sqrt(dx * dx + dy * dy + dz * dz), 1);
                }
            }
            catch { }
        }

        /// <summary>The body bag holding this brain, or null (the player is alive or
        /// gone). A body bag lets us still point at a dead player's remains.</summary>
        private static DynamicBodyBag BodyBagOf(Brain b)
        {
            foreach (var bag in AllBodyBags())
                if ((object)BagBrain(bag) == (object)b) return bag;

            // Fallback: the body bag's display name is normally part of the brain's
            // trackable name ("VAIDAM" -> "VAIDAM's Body Bag").
            string name = BrainName(b);
            if (!string.IsNullOrEmpty(name))
            {
                foreach (var bag in AllBodyBags())
                {
                    string dn = "";
                    try { dn = bag.PlayersDisplayName ?? ""; } catch { }
                    if (!string.IsNullOrEmpty(dn) &&
                        name.IndexOf(dn, StringComparison.OrdinalIgnoreCase) >= 0)
                        return bag;
                }
            }
            return null;
        }

        /// <summary>The brain inside a body bag. The game exposes this only as a
        /// private member, so read it by reflection.</summary>
        private static Brain BagBrain(DynamicBodyBag bag)
        {
            return Member(bag, "Brain") as Brain;
        }

        /// <summary>Reads a named property or field (public or not) from an object.</summary>
        private static object Member(object o, string name)
        {
            if (o == null) return null;
            var t = o.GetType();
            try
            {
                var p = t.GetProperty(name, BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
                if (p != null && p.CanRead) return p.GetValue(o, null);
            }
            catch { }
            try
            {
                var f = t.GetField(name, BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
                if (f != null) return f.GetValue(o);
            }
            catch { }
            return null;
        }

        /// <summary>Every body bag in the world (empty on error).</summary>
        private static List<DynamicBodyBag> AllBodyBags()
        {
            var list = new List<DynamicBodyBag>();
            try
            {
                var all = DynamicBodyBag.AllBodyBags;
                if (all != null) foreach (var bag in all) if (bag != null) list.Add(bag);
            }
            catch { }
            return list;
        }

        /// <summary>Players with position, distance from the local player and a
        /// self flag, nearest-first (offline players last).</summary>
        public static JArray PlayersReport()
        {
            var arr = new JArray();
            foreach (var o in PlayerRows()) arr.Add(o);
            return arr;
        }

        /// <summary>The game's current network session: for a client, the address
        /// of the server it is connected to. Read from
        /// NetworkManager.Instance.CurrentGameSession.</summary>
        public static JObject ServerInfo()
        {
            var o = new JObject();
            try
            {
                // All of these are static members of NetworkManager.
                try { o["state"] = NetworkManager.NetworkState.ToString(); } catch { }
                o["role"] = NetworkManager.IsServer ? "server" : "client";
                // NOTE: do NOT call NetworkManager.GetIPv4Address() here — it calls
                // native RakNet GetNumberOfAddresses and hard-crashes when there is
                // no peer (e.g. the extension polls `server` from the main menu).

                GameSession gs = NetworkManager.CurrentGameSession;
                if (gs == null) gs = SelectedSession();
                int connPing = 0;
                if (gs != null)
                {
                    o["name"] = gs.Name ?? "";
                    o["address"] = gs.Address ?? "";
                    o["port"] = gs.Port ?? "";
                    if (!string.IsNullOrEmpty(gs.MapName)) o["map"] = gs.MapName;
                    o["version"] = gs.Version ?? "";
                    o["maxPlayers"] = gs.MaxPlayers;
                    if (gs.Latency > 0) o["latency"] = gs.Latency;
                    if (gs.UpTime > 0) o["uptime"] = gs.UpTime;
                    if (gs.Password) o["password"] = true;
                    if (gs.SteamId != 0) o["steamId"] = gs.SteamId.ToString();
                }
                // The session's MapName is often null; fall back to the world.
                if (o["map"] == null) { try { o["map"] = WorldName(); } catch { } }

                // When there is no meta game session the client reached the host
                // over Steam P2P, addressed by a Steam id: expose the host id and
                // the live connection samples.
                var nmType = typeof(NetworkManager);
                o["hostId"] = StaticStr(nmType, "_hostId");
                o["hostSteamId"] = StaticStr(nmType, "_hostSteamId");
                o["hasP2P"] = StaticStr(nmType, "bHasSteamP2PConnections");
                o["lobby"] = StaticStr(nmType, "steamLobby");
                try { o["transport"] = NetworkManager.CurrentTransport != null ? NetworkManager.CurrentTransport.GetType().Name : ""; }
                catch { }
                // SampleConnections also reaches into native RakNet, so only call
                // it while a session is online.
                bool online = false;
                try { online = NetworkManager.NetworkState == NetworkState.Online; } catch { }
                if (online)
                {
                    try
                    {
                        var samples = new NetworkManager.NetClientSample[64];
                        NetworkManager.SampleConnections(samples);
                        var arr = new JArray();
                        foreach (var s in samples)
                        {
                            if (s.Id == 0 && string.IsNullOrEmpty(s.Name)) continue;
                            if (s.AvgPing > 0 && (connPing == 0 || s.AvgPing < connPing)) connPing = s.AvgPing;
                            arr.Add(new JObject
                            {
                                ["id"] = s.Id.ToString(),
                                ["name"] = s.Name ?? "",
                                ["ping"] = s.AvgPing,
                            });
                        }
                        if (arr.Count > 0) o["connections"] = arr;
                    }
                    catch (Exception ce) { o["connectionsError"] = ce.Message; }
                }
                // The live round-trip time from the connection samples is the
                // meaningful latency; the session's Latency is usually 0.
                if (connPing > 0) o["latency"] = connPing;
                // The session's Players count is stale (browser snapshot), so
                // report who is actually online right now.
                o["players"] = OnlinePlayerCount();
            }
            catch (Exception e) { o["error"] = e.Message; }
            return o;
        }

        /// <summary>Reads a static field (public or not) as a string.</summary>
        private static string StaticStr(Type t, string name)
        {
            try
            {
                var f = t.GetField(name, BindingFlags.Static | BindingFlags.Public | BindingFlags.NonPublic);
                if (f == null) return "";
                var v = f.GetValue(null);
                return v == null ? "" : v.ToString();
            }
            catch { return ""; }
        }

        /// <summary>The server-browser list the game last fetched, with address,
        /// players, latency, version and password flag.</summary>
        public static JArray ServerList()
        {
            var arr = new JArray();
            try
            {
                var list = Prop(null, "GameSessionList") as System.Collections.IEnumerable;
                if (list != null)
                {
                    foreach (var item in list)
                    {
                        var gs = item as GameSession;
                        if (gs == null) continue;
                        arr.Add(new JObject
                        {
                            ["sessionId"] = gs.SessionId,
                            ["name"] = gs.Name ?? "",
                            ["address"] = gs.Address ?? "",
                            ["port"] = gs.Port ?? "",
                            ["map"] = gs.MapName ?? "",
                            ["players"] = gs.Players,
                            ["maxPlayers"] = gs.MaxPlayers,
                            ["latency"] = gs.Latency,
                            ["password"] = gs.Password,
                            ["version"] = gs.Version ?? "",
                            ["uptime"] = gs.UpTime,
                            ["steamId"] = gs.SteamId.ToString(),
                        });
                    }
                }
            }
            catch { }
            return arr;
        }

        /// <summary>How many players are online right now (Brain.IsOnline), which
        /// is what "players" should show rather than the stale browser count.</summary>
        private static int OnlinePlayerCount()
        {
            int n = 0;
            try
            {
                var brains = Brain.PlayerBrains;
                if (brains != null)
                {
                    foreach (var b in brains.Values)
                    {
                        if (b == null) continue;
                        try { if (b.IsOnline) n++; } catch { }
                    }
                }
            }
            catch { }
            return n;
        }

        /// <summary>Diagnostic dump of the networking objects, to locate where the
        /// connected server's address lives (RakNet has no compile reference).</summary>
        public static JObject NetDump()
        {
            var o = new JObject();
            try
            {
                object nm = null;
                try
                {
                    var f = typeof(NetworkManager).GetField("Instance",
                        BindingFlags.Static | BindingFlags.Public | BindingFlags.NonPublic);
                    if (f != null) nm = f.GetValue(null);
                }
                catch { }
                o["instanceType"] = nm != null ? nm.GetType().FullName : "";
                o["hostClient"] = Dump(Prop(nm, "HostClient"));
                o["selected"] = Dump(SelectedSession());
                o["rakNet"] = Dump(Prop(nm, "rakNet"));
                o["transport"] = Dump(Prop(nm, "CurrentTransport"));
                o["steamLobby"] = Dump(Prop(nm, "steamLobby"));
                try
                {
                    var list = Prop(nm, "GameSessionList") as System.Collections.IEnumerable;
                    var arr = new JArray();
                    if (list != null)
                    {
                        int n = 0;
                        foreach (var s in list)
                        {
                            if (++n > 40) break;
                            var g = new JObject();
                            foreach (var name in new[] { "Name", "Address", "Port", "SteamId", "MapName", "Players" })
                            {
                                var v = Prop(s, name);
                                if (v != null) g[name] = v.ToString();
                            }
                            arr.Add(g);
                        }
                    }
                    o["sessions"] = arr;
                }
                catch (Exception se) { o["sessionsError"] = se.Message; }
            }
            catch (Exception e) { o["error"] = e.Message; }
            return o;
        }

        /// <summary>The server the player joined, from the server browser: the
        /// NetworkManager only sets CurrentGameSession for some transports, but
        /// ServerListManager keeps the selected/joined entry. Null if never set.</summary>
        private static GameSession SelectedSession()
        {
            try
            {
                var objs = UnityEngine.Resources.FindObjectsOfTypeAll(typeof(ServerListManager));
                foreach (var o in objs)
                {
                    var m = o as ServerListManager;
                    if (m == null) continue;
                    var cur = Member(m, "TargetServerItem") as GameSession;
                    if (cur != null) return cur;
                    var sel = Member(m, "_selectedSession") as GameSession;
                    if (sel != null) return sel;
                }
            }
            catch { }
            return null;
        }

        /// <summary>Reads a named property or field (public or not, instance or
        /// static) from an object, or null.</summary>
        private static object Prop(object o, string name)
        {
            var t = o != null ? o.GetType() : typeof(NetworkManager);
            try
            {
                var p = t.GetProperty(name, BindingFlags.Instance | BindingFlags.Static | BindingFlags.Public | BindingFlags.NonPublic);
                if (p != null && p.CanRead && p.GetIndexParameters().Length == 0)
                {
                    var get = p.GetGetMethod(true);
                    return p.GetValue(get != null && get.IsStatic ? null : o, null);
                }
            }
            catch { }
            try
            {
                var f = t.GetField(name, BindingFlags.Instance | BindingFlags.Static | BindingFlags.Public | BindingFlags.NonPublic);
                if (f != null) return f.GetValue(f.IsStatic ? null : o);
            }
            catch { }
            return null;
        }

        /// <summary>Shallow reflection dump: type, ToString and each non-null field
        /// or property stringified (capped).</summary>
        private static JToken Dump(object o)
        {
            if (o == null) return JValue.CreateNull();
            var t = o.GetType();
            var j = new JObject { ["type"] = t.FullName };
            try { j["toString"] = o.ToString(); } catch { }
            int n = 0;
            foreach (var f in t.GetFields(BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic))
            {
                if (f.Name.Contains("k__BackingField") || ++n > 60) continue;
                try { var v = f.GetValue(o); if (v != null) j[f.Name] = v.ToString(); } catch { }
            }
            foreach (var p in t.GetProperties(BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic))
            {
                if (!p.CanRead || p.GetIndexParameters().Length > 0 || ++n > 90) continue;
                try { var v = p.GetValue(o, null); if (v != null) j[p.Name] = v.ToString(); } catch { }
            }
            return j;
        }

        /// <summary>Resolves a player name to the live entity to track: their human
        /// (online, or a body still in the world) or their body bag when dead. Null
        /// when the name is unknown. Matches SteamName / trackable name, and human /
        /// body-bag display names, case-insensitive.</summary>
        public static Thing FindPlayerTarget(string name)
        {
            if (string.IsNullOrEmpty(name)) return null;
            try
            {
                var brains = Brain.PlayerBrains;
                if (brains != null)
                {
                    foreach (var b in brains.Values)
                    {
                        if (b == null) continue;
                        if (!string.Equals(BrainName(b), name, StringComparison.OrdinalIgnoreCase)) continue;
                        Human h = null;
                        try { h = b.ParentHuman; } catch { }
                        if (h != null) return h;
                        var bag = BodyBagOf(b);
                        if (bag != null) return bag;
                    }
                }
            }
            catch { }
            foreach (var bag in AllBodyBags())
            {
                string dn = "";
                try { dn = bag.PlayersDisplayName ?? ""; } catch { }
                if (string.Equals(dn, name, StringComparison.OrdinalIgnoreCase)) return bag;
            }
            foreach (var h in AllPlayers())
            {
                string dn = "";
                try { dn = h.DisplayName ?? ""; } catch { }
                if (string.Equals(dn, name, StringComparison.OrdinalIgnoreCase)) return h;
            }
            return null;
        }

        /// <summary>The world position of a chip host, for the HUD target.</summary>
        public static bool TryChipPosition(ChipHandle handle, out Vector3 pos)
        {
            pos = Vector3.zero;
            var thing = handle != null ? handle.Holder as Thing : null;
            if (thing == null) return false;
            try { pos = thing.transform.position; return true; }
            catch { return false; }
        }

        private const int MaxLoaderOps = 200000;

        private static int LineNumberOf(ProgrammableChip chip)
        {
            try { return (int)chip.LineNumber; } catch { return -1; }
        }

        /// <summary>
        /// Executes a straight-line loader until it completes (PC wraps back to
        /// the start or jumps backwards), errors, or hits a bounded fallback
        /// budget. Executes one instruction at a time so the wrap is visible;
        /// stops on the first chip error instead of re-running the faulting
        /// instruction (which both stalls the main thread and repeats its side
        /// effects -- see review C5, `put db -1`).
        /// </summary>
        private static int RunLoader(ProgrammableChip chip, string loader)
        {
            int lines = Math.Max(1, LineCount(loader));
            int budget = Math.Min(MaxLoaderOps, Math.Max(4096, lines * 16));
            int startLine = LineNumberOf(chip);
            if (startLine < 0) startLine = 0;
            int prevLine = startLine;
            int ops = 0;
            while (ops < budget)
            {
                var err = ErrorOf(chip);
                if (err != null)
                    throw new BenchError("loader-error",
                        "the chip errored while its one-time loader ran (run it once more after fixing it): " +
                        err.ToString(Newtonsoft.Json.Formatting.None));
                int line = LineNumberOf(chip);
                if (ops > 0 && line >= 0 && (line <= startLine || line < prevLine || line >= lines))
                    break; // completed: PC wrapped to the top / past the source / jumped backwards
                try { chip.Execute(1); }
                catch (Exception ex)
                {
                    throw new BenchError("loader-error",
                        "the chip threw while its one-time loader ran: " + ex.Message);
                }
                ops++;
                prevLine = line;
            }
            var lerr = ErrorOf(chip);
            if (lerr != null)
                throw new BenchError("loader-error",
                    "the chip errored while its one-time loader ran (run it once more after fixing it): " +
                    lerr.ToString(Newtonsoft.Json.Formatting.None));
            return ops;
        }

        private static JObject BuildPushResult(ChipHandle handle, string code, int loaderChunks, int loaderOps)
        {
            var o = new JObject
            {
                ["chip"] = handle.ToJson(),
                ["lines"] = LineCount(code),
                ["loaders"] = loaderChunks,
                ["loaderOps"] = loaderOps,
            };
            var err = ErrorOf(handle.Chip);
            if (err != null) o["compileError"] = err;
            return o;
        }

        /// <summary>
        /// Uploads `code` (running each loader chunk once first, so data segments
        /// and hoisted setup writes land before the runtime starts). `reset`
        /// defaults to true (the historical behavior); false skips the chip
        /// Reset() calls. This synchronous path is for a simulating host / local
        /// world; a multiplayer client uses PushClientAsync.
        /// </summary>
        public static JObject Push(ChipHandle handle, string code, List<string> loaders, bool reset = true)
        {
            var chip = handle.Chip;
            if (chip == null) throw new BenchError("no-chip", "selected holder is not a ProgrammableChip");
            if (!GameManager.RunSimulation)
                throw new BenchError("internal", "client push requires asynchronous dispatch");

            // A trailing newline would become an empty last line on the chip, so
            // trim it (and from the one-time loaders) before loading the source.
            code = (code ?? "").TrimEnd('\r', '\n');

            int loaderChunks = 0;
            int loaderOps = 0;
            if (loaders != null)
            {
                foreach (var loader in loaders)
                {
                    if (string.IsNullOrEmpty(loader)) continue;
                    loaderChunks++;
                    string trimmed = loader.TrimEnd('\r', '\n');
                    if (reset) chip.Reset();
                    chip.SetSourceCode(trimmed);
                    loaderOps += RunLoader(chip, trimmed);
                }
            }

            if (reset) chip.Reset();
            chip.SetSourceCode(code);
            return BuildPushResult(handle, code, loaderChunks, loaderOps);
        }

        /// <summary>
        /// Client-mode push: a dedicated-server client does not run the chip; it
        /// uploads source via SendUpdate() and the host compiles/executes it.
        /// Waiting for the host used to Thread.Sleep on the Unity main thread
        /// (freezing the client); now each wait is a deferred main-thread action
        /// (`runAfter`), so the game keeps running. The fixed 0.8s loader / 0.4s
        /// runtime delays remain because a client cannot observe the host running
        /// the loader.
        /// </summary>
        public static bool PushClientAsync(
            ChipHandle handle, string code, List<string> loaders, bool reset,
            Action<float, Action> runAfter, Action<JObject, Exception> complete)
        {
            var chip = handle.Chip;
            if (chip == null) throw new BenchError("no-chip", "selected holder is not a ProgrammableChip");
            if (GameManager.RunSimulation) return false;

            if (loaders == null) loaders = new List<string>();
            code = (code ?? "").TrimEnd('\r', '\n');
            int loaderChunks = 0;
            int index = 0;

            Action<Exception> fail = ex =>
            {
                if (ex is BenchError) complete(null, ex);
                else complete(null, new BenchError("internal", ex.Message));
            };

            Action finishRuntime = null;
            Action nextLoader = null;
            finishRuntime = () =>
            {
                try
                {
                    if (reset) chip.Reset();
                    chip.SetSourceCode(code);
                    try { chip.SendUpdate(); } catch { }
                    runAfter(0.4f, () =>
                    {
                        try { complete(BuildPushResult(handle, code, loaderChunks, 0), null); }
                        catch (Exception ex) { fail(ex); }
                    });
                }
                catch (Exception ex) { fail(ex); }
            };
            nextLoader = () =>
            {
                try
                {
                    while (index < loaders.Count && string.IsNullOrEmpty(loaders[index])) index++;
                    if (index < loaders.Count)
                    {
                        string loader = loaders[index++].TrimEnd('\r', '\n');
                        chip.SetSourceCode(loader);
                        try { chip.SendUpdate(); } catch { }
                        loaderChunks++;
                        runAfter(0.8f, nextLoader);
                        return;
                    }
                    finishRuntime();
                }
                catch (Exception ex) { fail(ex); }
            };

            nextLoader();
            return true;
        }

        // -- devices ----------------------------------------------------------

        public static ILogicable Port(ICircuitHolder holder, int index, int network)
        {
            if (holder == null) return null;
            try { return holder.GetLogicableFromIndex(index, network); }
            catch { return null; }
        }

        /// <summary>The cable network on a device's connection `conn` (the IC10
        /// `d:c` operand), whose Channel0..7 are shared with everything else on
        /// that cable. Null when the device is not IConnected or the connection
        /// does not exist.</summary>
        public static ILogicable Connection(ILogicable dev, int conn)
        {
            var connected = dev as IConnected;
            if (connected == null) return null;
            try { return connected.GetNetwork(conn); } catch { return null; }
        }

        /// <summary>
        /// The port devices. `index < 0` means the host itself (`db` in IC10: the
        /// device the chip is mounted on). Otherwise CircuitHousing exposes a
        /// public ILogicable[] Devices array (index = dN); fall back to
        /// GetLogicableFromIndex.
        /// </summary>
        public static ILogicable PortDevice(ICircuitHolder holder, int index)
        {
            if (holder == null) return null;
            if (index < 0) return holder as ILogicable; // "db" = the host device
            // Suits/tablets bind ports directly to worn items (so
            // GetLogicableFromIndex yields a Thing); a CircuitHousing binds them
            // to cable networks, so its Devices[] array holds the real device.
            var dev = Port(holder, index, 0);
            if (dev is Thing) return dev;
            var arr = DevicesArray(holder);
            if (arr != null && index < arr.Length)
            {
                var d = arr.GetValue(index) as ILogicable;
                if (d != null) return d;
            }
            return dev;
        }

        /// <summary>Find a device by its ReferenceId, searching every circuit
        /// holder's cable network. Used to observe devices a script addresses by
        /// ReferenceId rather than through a port. Returns null when not found.</summary>
        public static ILogicable DeviceById(int id)
        {
            List<ICircuitHolder> holders;
            try { holders = CircuitHolders.AllCircuitHolders.ToList(); }
            catch { return null; }
            foreach (var h in holders)
            {
                if (h == null) continue;
                try
                {
                    var d = h.GetLogicableFromId(id);
                    if (d != null) return d;
                }
                catch { }
            }
            return null;
        }

        /// <summary>Resolves a device ReferenceId to the world Thing carrying it, so
        /// the HUD can follow it. Null when the id is unknown or the device is not a
        /// Thing (the editor's "track" button on a device row uses this).</summary>
        public static Thing ThingById(int id)
        {
            return DeviceById(id) as Thing;
        }

        /// <summary>Describe a device by ReferenceId (logic + slots), or null when
        /// no device with that id is found on any circuit holder's network.</summary>
        public static JObject DescribeDeviceById(int id)
        {
            var dev = DeviceById(id);
            if (dev == null) return null;
            var e = DeviceEntry("id:" + id, dev, null);
            e["id"] = id;
            return e;
        }

        /// <summary>Enumerate world devices (any ILogicable with a ReferenceId),
        /// optionally filtered by PrefabName / display-name substring, and describe
        /// each. Bridges IC10's lb/lbn (find devices by type + name) for debugging
        /// devices that are not wired to a port.</summary>
        public static JArray FindDevices(string prefab, string name, int max)
        {
            var outp = new JArray();
            System.Collections.IEnumerable things = null;
            try
            {
                var ty = typeof(Thing);
                const BindingFlags sf = BindingFlags.Static | BindingFlags.Public | BindingFlags.NonPublic;
                object v = null;
                var fi = ty.GetField("AllThings", sf);
                if (fi != null) v = fi.GetValue(null);
                if (v == null)
                {
                    var pi = ty.GetProperty("AllThings", sf);
                    if (pi != null) v = pi.GetValue(null, null);
                }
                things = v as System.Collections.IEnumerable;
            }
            catch { }
            if (things == null)
            {
                try { things = UnityEngine.Resources.FindObjectsOfTypeAll(typeof(Thing)); } catch { }
            }
            if (things == null) return outp;
            foreach (var ob in things)
            {
                var t = ob as Thing;
                if (t == null || t.ReferenceId == 0) continue;
                if (!(t is ILogicable)) continue;
                if (!string.IsNullOrEmpty(prefab) && t.PrefabName != prefab) continue;
                if (!string.IsNullOrEmpty(name))
                {
                    var cn = GetMember(t, "CustomName");
                    var disp = cn != null && cn.ToString() != "" ? cn.ToString() : t.name;
                    if (disp == null || disp.IndexOf(name, System.StringComparison.OrdinalIgnoreCase) < 0) continue;
                }
                outp.Add(DescribeLogicable(t));
                if (max > 0 && outp.Count >= max) break;
            }
            return outp;
        }

        /// <summary>The data-cable-network device list of a chip's host device
        /// (what lb/lbn see on that network), for debugging without port wiring.</summary>
        public static JArray NetworkDevices(object holder)
        {
            var outp = new JArray();
            if (holder == null) return outp;
            var net = GetMember(holder, "DataCableNetwork") ?? GetMember(holder, "CableNetwork");
            if (net == null) return outp;
            var list = GetMember(net, "DataDeviceList") ?? GetMember(net, "_dataDeviceList");
            var arr = list as System.Collections.IEnumerable;
            if (arr == null) return outp;
            foreach (var d in arr)
            {
                if (d == null) continue;
                outp.Add(DescribeLogicable(d));
            }
            return outp;
        }

        /// <summary>The host's port binding labels (db, d0..d5) from GetLogicBindings.</summary>
        private static string[] BindingLabels(ICircuitHolder holder)
        {
            try
            {
                var list = holder.GetLogicBindings();
                if (list == null || list.Count == 0) return null;
                var arr = new string[list.Count];
                for (int i = 0; i < list.Count; i++)
                    arr[i] = list[i] != null ? list[i].Label : null;
                return arr;
            }
            catch { return null; }
        }

        private static string BindingFor(string[] labels, int index)
        {
            if (labels == null) return null;
            int i = index < 0 ? 0 : index + 1; // 7 entries: db, d0..d5
            if (labels.Length == 6 && index >= 0) i = index; // 6 entries: d0..d5
            if (i < 0 || i >= labels.Length) return null;
            return labels[i];
        }

        private static readonly Dictionary<Type, FieldInfo> DevicesFields = new Dictionary<Type, FieldInfo>();

        private static Array DevicesArray(ICircuitHolder holder)
        {
            if (holder == null) return null;
            var type = holder.GetType();
            FieldInfo f;
            if (!DevicesFields.TryGetValue(type, out f))
            {
                f = type.GetField("Devices", BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
                DevicesFields[type] = f;
            }
            if (f == null) return null;
            try { return f.GetValue(holder) as Array; } catch { return null; }
        }

        /// <summary>Diagnostic dump of how ports/devices are wired for a holder.</summary>
        public static JObject PortsReport(ChipHandle handle)
        {
            var holder = handle.Holder;
            var o = new JObject { ["chip"] = handle.ToJson() };
            o["holder"] = DescribeHolder(holder);
            var labels = BindingLabels(holder);
            if (labels != null) o["bindings"] = new JArray(labels);
            o["devices"] = DescribeArray(DevicesArray(holder));
            o["deviceIds"] = RawArray(GetMember(holder, "_DeviceIDs"));
            o["deviceLabels"] = RawArray(GetMember(holder, "_DeviceLabels"));
            o["inputNetwork1"] = DescribeArray(GetMember(holder, "_inputNetwork1DevicesSorted") as Array);

            var lookups = new JArray();
            for (int d = 0; d < Ports; d++)
            {
                for (int n = 0; n < 2; n++)
                {
                    var dev = Port(holder, d, n);
                    if (dev == null) continue;
                    var e = DescribeLogicable(dev);
                    e["deviceIndex"] = d;
                    e["networkIndex"] = n;
                    lookups.Add(e);
                }
            }
            o["lookups"] = lookups;
            return o;
        }

        private static object GetMember(object o, string name)
        {
            if (o == null) return null;
            var t = o.GetType();
            var f = t.GetField(name, BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
            if (f != null) { try { return f.GetValue(o); } catch { } }
            var p = t.GetProperty(name, BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
            if (p != null) { try { return p.GetValue(o); } catch { } }
            return null;
        }

        private static JArray RawArray(object value)
        {
            var arr = value as Array;
            var outArr = new JArray();
            if (arr == null) return outArr;
            for (int i = 0; i < arr.Length; i++)
            {
                var v = arr.GetValue(i);
                outArr.Add(v == null ? JValue.CreateNull() : new JValue(v.ToString()));
            }
            return outArr;
        }

        private static JArray DescribeArray(Array arr)
        {
            var outArr = new JArray();
            if (arr == null) return outArr;
            for (int i = 0; i < arr.Length; i++)
            {
                var item = arr.GetValue(i);
                if (item == null) { outArr.Add(JValue.CreateNull()); continue; }
                outArr.Add(DescribeLogicable(item));
            }
            return outArr;
        }

        /// <summary>Diagnostic dump of the holder's chip-related properties.</summary>
        public static JObject DescribeHolder(object holder)
        {
            var o = new JObject { ["type"] = holder != null ? holder.GetType().FullName : null };
            var props = new JArray();
            if (holder != null)
            {
                foreach (var p in ChipProperties(holder.GetType()))
                {
                    var e = new JObject { ["name"] = p.Name, ["propType"] = p.PropertyType.Name };
                    try
                    {
                        var v = p.GetValue(holder);
                        if (v == null) { e["value"] = JValue.CreateNull(); }
                        else
                        {
                            e["valueType"] = v.GetType().FullName;
                            var thing = v as Thing;
                            if (thing != null) { e["prefab"] = thing.PrefabName; }
                            var g = v.GetType().GetMethod(
                                "Get", BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic,
                                null, Type.EmptyTypes, null);
                            if (g != null)
                            {
                                var r = g.Invoke(v, null);
                                if (r == null) { e["get"] = JValue.CreateNull(); }
                                else
                                {
                                    e["get"] = r.GetType().FullName;
                                    var rt = r as Thing;
                                    if (rt != null) { e["getPrefab"] = rt.PrefabName; }
                                }
                            }
                        }
                    }
                    catch (Exception ex) { e["error"] = ex.Message; }
                    props.Add(e);
                }
            }
            o["chipProps"] = props;
            return o;
        }

        private static JObject DescribeLogicable(object dev)
        {
            var o = new JObject { ["type"] = dev.GetType().Name };
            var thing = dev as Thing;
            if (thing != null)
            {
                o["prefab"] = thing.PrefabName;
                var cn = GetMember(thing, "CustomName");
                var cns = cn != null ? cn.ToString() : "";
                o["name"] = cns != "" ? cns : thing.name;
                o["id"] = thing.ReferenceId;
            }
            var lg = dev as ILogicable;
            if (lg != null)
            {
                try { o["hash"] = lg.GetPrefabHash(); } catch { }
                var vals = new JObject();
                foreach (LogicType t in Enum.GetValues(typeof(LogicType)))
                {
                    if ((int)t == 0) continue;
                    try { if (lg.CanLogicRead(t)) vals[t.ToString()] = Num(lg.GetLogicValue(t)); } catch { }
                }
                o["logic"] = vals;
                int totalSlots = 0;
                try { totalSlots = lg.TotalSlots; } catch { }
                if (totalSlots > 0)
                {
                    var slots = new JArray();
                    int n = Math.Min(totalSlots, 16);
                    for (int i = 0; i < n; i++)
                    {
                        var slot = new JObject { ["index"] = i, ["logic"] = new JObject() };
                        foreach (LogicSlotType st in Enum.GetValues(typeof(LogicSlotType)))
                        {
                            if ((int)st == 0) continue;
                            try { if (lg.CanLogicRead(st, i)) slot["logic"][st.ToString()] = Num(lg.GetLogicValue(st, i)); } catch { }
                        }
                        slots.Add(slot);
                    }
                    if (slots.Count > 0) o["slots"] = slots;
                }
            }
            var channels = ConnectionChannels(lg);
            if (channels != null) o["channels"] = channels;
            var probe = ProbeProps(dev);
            if (probe != null) o["probe"] = probe;
            return o;
        }

        /// <summary>Reflection probe for a few device state flags (diagnostics).</summary>
        private static JObject ProbeProps(object dev)
        {
            var type = dev.GetType();
            if (!type.Name.Contains("Jetpack")) return null;
            var o = new JObject();
            foreach (var name in new[] { "JetPackActivate", "PropulsionActive", "IsThrusting", "HasPropellent", "PropellantDelta", "On" })
            {
                var p = type.GetProperty(name, BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
                if (p != null && p.CanRead)
                {
                    try { o[name] = (p.GetValue(dev) ?? "").ToString(); } catch { }
                }
            }
            return o;
        }

        public static LogicType ParseLogic(string name)
        {
            if (string.IsNullOrEmpty(name)) throw new BenchError("unknown-logic", "empty logic type");
            try { return (LogicType)Enum.Parse(typeof(LogicType), name, true); }
            catch { throw new BenchError("unknown-logic", "unknown logic type \"" + name + "\""); }
        }

        public static LogicSlotType ParseSlot(string name)
        {
            if (string.IsNullOrEmpty(name)) throw new BenchError("unknown-logic", "empty slot type");
            try { return (LogicSlotType)Enum.Parse(typeof(LogicSlotType), name, true); }
            catch { throw new BenchError("unknown-logic", "unknown slot type \"" + name + "\""); }
        }

        public static void SetLogic(ILogicable dev, string logic, int slot, bool hasSlot, double value, bool force = false, bool pulse = false)
        {
            if (dev == null) throw new BenchError("no-device", "no device on that port");
            // A cable network is not ISetable, so the host's SetLogicFromClient
            // handler cannot apply a channel write: a multiplayer client has no
            // vanilla route to the network. Fail with a clear message instead of
            // sending a message the host will reject (the host, including a host
            // with clients connected, writes locally and works).
            if (!GameManager.RunSimulation && dev is CableNetwork)
                throw new BenchError("needs-host", "network-channel writes must reach the host: connect the tool to the host's mod, or write the channel from a chip program");
            if (hasSlot)
            {
                var st = ParseSlot(logic);
                if (slot < 0)
                    throw new BenchError("bad-request", "slot index must be >= 0 (got " + slot + ")");
                var sw = dev as ISlotWriteable;
                if (sw == null)
                    throw new BenchError("slot-unsupported", "this device is not slot-writeable");
                try
                {
                    if (!force && !sw.CanLogicWrite(st, slot))
                        throw new BenchError("unknown-logic", logic + " is not writable on slot " + slot + " of this device (use force)");
                    // SetLogicFromClient carries only a LogicType, not a slot, so
                    // a client cannot relay a slot write to the host.
                    if (!GameManager.RunSimulation)
                        throw new BenchError("needs-host", "slot writes must reach the host: connect the tool to the host's mod, or write the slot from a chip program");
                    if (pulse) sw.SetLogicValue(st, slot, 0.0); // rising edge for momentary logic
                    sw.SetLogicValue(st, slot, value);
                }
                catch (BenchError) { throw; }
                catch (Exception ex) { throw new BenchError("internal", "write slot " + slot + " " + logic + ": " + ex.Message); }
                return;
            }
            var t = ParseLogic(logic);
            try
            {
                if (!force && !dev.CanLogicWrite(t)) throw new BenchError("unknown-logic", logic + " is not writable on this device (use force)");

                // In multiplayer a client does not simulate the world. Device
                // SetLogicValue for action logics (Open, Mode, Activate, Lock,
                // On) routes through OnServer.Interact, which returns immediately
                // unless GameManager.RunSimulation is true, so the write silently
                // does nothing. The host only honours writes it receives as a
                // SetLogicFromClient message, so relay through the network there.
                if (!GameManager.RunSimulation)
                {
                    // Interaction logics (Open/Mode/Activate/Lock/On/Color) are
                    // driven by an Interactable. On a client, Device.SetLogicValue
                    // routes through OnServer.Interact, which is a no-op, so send
                    // the interaction to the host instead (RequestInteractionToServer).
                    var action = InteractableFor(t);
                    if (action.HasValue && dev is Thing it && TryFindInteractable(it, action.Value, out var ia))
                    {
                        if (pulse) NetworkClient.Interact(ia, 0);
                        NetworkClient.Interact(ia, (int)Math.Round(value));
                        return;
                    }
                    // Plain values (Setting, ...) work on the host only for
                    // ISetable devices; relay as SetLogicFromClient.
                    if (TryRefId(dev, out long refId))
                    {
                        if (pulse) NetworkClient.SendToServer(new SetLogicFromClient { LogicId = refId, LogicType = t, Value = 0.0 });
                        NetworkClient.SendToServer(new SetLogicFromClient { LogicId = refId, LogicType = t, Value = value });
                        return;
                    }
                }

                if (pulse) dev.SetLogicValue(t, 0.0); // rising edge for momentary logic
                dev.SetLogicValue(t, value);
            }
            catch (BenchError) { throw; }
            catch (Exception ex) { throw new BenchError("internal", "write " + logic + ": " + ex.Message); }
        }

        /// <summary>The device's ReferenceId (what SetLogicFromClient expects).
        /// Static worlds and hosts are simulated locally, so this is only used to
        /// relay client writes to the host.</summary>
        private static bool TryRefId(object dev, out long id)
        {
            id = 0;
            try
            {
                if (dev is Thing th) { id = Convert.ToInt64(th.ReferenceId); return id != 0; }
                var p = dev.GetType().GetProperty("ReferenceId");
                if (p == null) return false;
                id = Convert.ToInt64(p.GetValue(dev));
                return id != 0;
            }
            catch { return false; }
        }

        /// <summary>Map an interaction logic to the device Interactable that
        /// drives it, or null for plain value logic.</summary>
        private static InteractableType? InteractableFor(LogicType t)
        {
            switch (t)
            {
                case LogicType.Open: return InteractableType.Open;
                case LogicType.Mode: return InteractableType.Mode;
                case LogicType.Activate: return InteractableType.Activate;
                case LogicType.Lock: return InteractableType.Lock;
                case LogicType.On: return InteractableType.OnOff;
                case LogicType.Color: return InteractableType.Color;
                default: return null;
            }
        }

        /// <summary>The device's Interactable whose action matches (e.g. Open).</summary>
        private static bool TryFindInteractable(Thing thing, InteractableType type, out Interactable found)
        {
            found = null;
            var list = thing.Interactables;
            if (list == null) return false;
            for (int i = 0; i < list.Count; i++)
            {
                var ia = list[i];
                if (ia != null && ia.Action == type) { found = ia; return true; }
            }
            return false;
        }

        /// <summary>The chip's _Registers array, or null. _Registers[0..15] are
        /// r0..r15; sp/ra live further along at the indices stored in
        /// _StackPointerIndex / _ReturnAddressIndex (16 and 17 by default).</summary>
        public static double[] ReadRegisters(ProgrammableChip chip)
        {
            try { return FRegs?.GetValue(chip) as double[]; } catch { return null; }
        }

        public static double GetLogic(ILogicable dev, string logic, int slot, bool hasSlot)
        {
            if (dev == null) throw new BenchError("no-device", "no device on that port");
            try
            {
                if (hasSlot)
                {
                    if (slot < 0)
                        throw new BenchError("bad-request", "slot index must be >= 0 (got " + slot + ")");
                    var st = ParseSlot(logic);
                    if (!dev.CanLogicRead(st, slot))
                        throw new BenchError("unknown-logic", logic + " is not readable on slot " + slot + " of this device");
                    return dev.GetLogicValue(st, slot);
                }
                var t = ParseLogic(logic);
                if (!dev.CanLogicRead(t))
                    throw new BenchError("unknown-logic", logic + " is not readable on this device");
                return dev.GetLogicValue(t);
            }
            catch (BenchError) { throw; }
            catch (Exception ex) { throw new BenchError("internal", "read " + logic + ": " + ex.Message); }
        }

        // -- state ------------------------------------------------------------

        public static JToken Num(double v)
        {
            if (double.IsNaN(v) || double.IsInfinity(v)) return JValue.CreateNull();
            return new JValue(v);
        }

        public static JObject BuildState(ChipHandle handle, JToken include, bool allStack)
        {
            var chip = handle.Chip;
            if (chip == null) throw new BenchError("no-chip", "selected holder is not a ProgrammableChip");
            var want = include ?? new JArray("registers", "stack", "devices", "program", "errors");
            bool Has(string s) => want.Type == JTokenType.Array && want.ToObject<List<string>>().Contains(s);

            var st = new JObject { ["chip"] = handle.ToJson() };
            st["paused"] = Paused();

            double[] regs = null;
            try { regs = FRegs?.GetValue(chip) as double[]; } catch { }
            int? spField = IntField(FSp, chip);
            int? raField = IntField(FRa, chip);
            int? pc = IntField(FExec, chip);

            if (Has("registers"))
            {
                var r = new JObject();
                if (regs != null)
                {
                    // _Registers[0..15] are r0..r15; sp/ra live further along, at
                    // the indices held in _StackPointerIndex / _ReturnAddressIndex
                    // (16 and 17 by default), so read those slots.
                    int n = Math.Min(regs.Length, 16);
                    for (int i = 0; i < n; i++) r["r" + i] = Num(regs[i]);
                    int spi = spField ?? 16, rai = raField ?? 17;
                    if (spi >= 0 && spi < regs.Length) r["sp"] = Num(regs[spi]);
                    if (rai >= 0 && rai < regs.Length) r["ra"] = Num(regs[rai]);
                }
                st["registers"] = r;
            }

            if (Has("stack"))
            {
                int size = 0;
                try { size = chip.GetStackSize(); } catch { }
                if (size <= 0 && FStack != null) { try { size = ((double[])FStack.GetValue(chip))?.Length ?? 0; } catch { } }
                // sp lives at _Registers[_StackPointerIndex] (see the registers
                // section); fall back to 0 when neither is readable.
                int spi = spField ?? 16;
                int spv = (regs != null && spi >= 0 && spi < regs.Length) ? (int)regs[spi] : 0;
                int limit = allStack ? size : Math.Min(size, Math.Max(spv + 4, 16));
                double[] stack = null;
                try { stack = FStack?.GetValue(chip) as double[]; } catch { }
                var values = new JObject();
                for (int i = 0; i < limit; i++)
                {
                    double v;
                    if (stack != null && i < stack.Length) v = stack[i];
                    else { try { v = chip.ReadMemory(i); } catch { break; } }
                    values[i.ToString()] = Num(v);
                }
                st["stack"] = new JObject { ["size"] = size, ["sp"] = spv, ["values"] = values };
            }

            if (pc.HasValue) st["pc"] = pc.Value;
            try { st["line"] = GameApi.Num(chip.LineNumber); } catch { }

            if (Has("program"))
            {
                int current = -1;
                try { current = (int)Math.Round(chip.LineNumber); } catch { }
                st["program"] = new JObject
                {
                    ["lines"] = LineCount(SourceOf(chip)),
                    ["current"] = current,
                };
            }

            // Always return the same object shape, with an empty code and
            // line -1 when there is no error.
            if (Has("errors")) st["errors"] = ErrorOf(chip) ?? NoError();

            if (Has("devices"))
            {
                st["devices"] = BuildDevices(handle.Holder);
            }
            return st;
        }

        private static JArray BuildDevices(ICircuitHolder holder)
        {
            var list = new JArray();
            if (holder == null) return list;
            var labels = BindingLabels(holder);
            // `db` is the device the chip is mounted on (the host). On a device
            // host like an Air Conditioner this is how the program drives it.
            var host = holder as ILogicable;
            if (host != null) list.Add(DeviceEntry("db", host, BindingFor(labels, -1)));
            // Always emit every port (empty ones included) so the count matches
            // the host's bindings (d0..d5).
            for (int port = 0; port < Ports; port++)
            {
                ILogicable dev = null;
                try { dev = PortDevice(holder, port); }
                catch { }
                list.Add(DeviceEntry("d" + port, dev, BindingFor(labels, port)));
            }
            return list;
        }

        /// <summary>Describe a logicable device (logic values + slots) as JSON,
        /// the same shape BuildDevices uses. Returns null when dev is null.</summary>
        public static JObject DeviceEntry(string label, ILogicable dev, string binding)
        {
            var entry = new JObject { ["port"] = label };
            if (!string.IsNullOrEmpty(binding)) entry["binding"] = binding;

            if (dev == null)
            {
                entry["present"] = false;
                entry["logic"] = new JObject();
                return entry;
            }
            entry["present"] = true;
            // The ReferenceId, so an editor can address the device by id (a HUD
            // target, a readById, ...) without knowing which port it is on.
            long refId;
            if (TryRefId(dev, out refId)) entry["id"] = (int)refId;

            var logic = new JObject();
            foreach (LogicType t in Enum.GetValues(typeof(LogicType)))
            {
                if ((int)t == 0) continue;
                try
                {
                    if (!dev.CanLogicRead(t)) continue;
                    logic[t.ToString()] = Num(dev.GetLogicValue(t));
                }
                catch { }
            }
            entry["logic"] = logic;

            // Logic slots (inventories): e.g. a suit has 8 slots with
            // Occupied / OccupantHash / Quantity / Class / PrefabHash / ...
            int totalSlots = 0;
            try { totalSlots = dev.TotalSlots; } catch { }
            if (totalSlots > 0)
            {
                var slots = new JArray();
                int n = Math.Min(totalSlots, 16);
                for (int i = 0; i < n; i++)
                {
                    var slot = new JObject { ["index"] = i, ["logic"] = new JObject() };
                    foreach (LogicSlotType st in Enum.GetValues(typeof(LogicSlotType)))
                    {
                        if ((int)st == 0) continue;
                        try
                        {
                            if (!dev.CanLogicRead(st, i)) continue;
                            slot["logic"][st.ToString()] = Num(dev.GetLogicValue(st, i));
                        }
                        catch { }
                    }
                    slots.Add(slot);
                }
                if (slots.Count > 0) entry["slots"] = slots;
            }

            // Cable-network channels: an IConnected device exposes one network
            // per data port, and each network carries eight shared Channel0..7
            // values that IC10 addresses as `d<port>:<conn> Channel<n>`.
            var channels = ConnectionChannels(dev);
            if (channels != null) entry["channels"] = channels;

            var thing = dev as Thing;
            if (thing != null)
            {
                entry["prefab"] = thing.PrefabName;
                try
                {
                    var custom = FCustomName?.GetValue(thing) as string;
                    if (!string.IsNullOrEmpty(custom)) entry["name"] = custom;
                }
                catch { }
            }
            var probe = ProbeProps(dev);
            if (probe != null) entry["probe"] = probe;
            return entry;
        }

        /// <summary>
        /// The cable-network channels of a device: for each data connection it
        /// has (a Logic Memory has two), the eight shared Channel0..7 values of
        /// that network. IC10 reads/writes them as `dN:conn ChannelM`. Returns
        /// null for a device that is not on a cable network.
        /// </summary>
        private static JArray ConnectionChannels(ILogicable dev)
        {
            var connected = dev as IConnected;
            if (connected == null) return null;
            var arr = new JArray();
            for (int conn = 0; conn < 4; conn++)
            {
                CableNetwork net;
                try { net = connected.GetNetwork(conn); } catch { break; }
                if (net == null) continue;
                var vals = new JArray();
                for (int c = 0; c < 8; c++)
                {
                    double v = double.NaN;
                    try { v = net.GetLogicValue((LogicType)((int)LogicType.Channel0 + c)); } catch { }
                    vals.Add(Num(v));
                }
                arr.Add(new JObject { ["port"] = conn, ["net"] = net.ReferenceId, ["channels"] = vals });
            }
            return arr.Count > 0 ? arr : null;
        }

        public static JObject NoError()
        {
            return new JObject
            {
                ["code"] = "",
                ["compilation"] = false,
                ["line"] = -1,
                ["lineText"] = "",
            };
        }

        /// <summary>The chip's error state in one consistent shape, or null when
        /// there is no error.</summary>
        public static JObject ErrorOf(ProgrammableChip chip)
        {
            try
            {
                string code = chip.GetErrorCode();
                bool compilation = false;
                try { compilation = chip.CompilationError; } catch { }
                string lineText = "";
                try { lineText = chip.ErrorLineNumberString; } catch { }
                int line = -1;
                if (!string.IsNullOrEmpty(lineText)) int.TryParse(lineText, out line);
                // No error at all: the game reports lineText "0" (line 0), which
                // is not a real error line (those are 1-based), so treat <= 0 as none.
                if (string.IsNullOrEmpty(code) && !compilation && line <= 0) return null;
                return new JObject
                {
                    ["code"] = code ?? "",
                    ["compilation"] = compilation,
                    ["line"] = line,
                    ["lineText"] = lineText ?? "",
                };
            }
            catch { return null; }
        }

        // -- world / saves ----------------------------------------------------

        public static bool Paused()
        {
            try { return WorldManager.IsGamePaused; } catch { return false; }
        }

        public static string GameStateName()
        {
            try { return GameManager.GameState.ToString(); } catch { return ""; }
        }

        public static string WorldName()
        {
            try { return WorldManager.CurrentWorldName; } catch { return ""; }
        }

        /// <summary>Active Unity scene name (diagnostics).</summary>
        public static string SceneName()
        {
            try { return UnityEngine.SceneManagement.SceneManager.GetActiveScene().name; }
            catch { return ""; }
        }

        /// <summary>
        /// Returns null when loading a save is safe (we are at the main menu),
        /// otherwise a human-readable reason why it is refused. Policy: the game
        /// state must be None and the active scene must be the main-menu scene
        /// "Base"; the existing long-boot fallback (after 180s, any non-empty,
        /// non-Splash scene) is retained for unusual menu scene names. Calling
        /// LoadGame from inside a world leaves it stuck in Loading / "failed to
        /// start game", so world.load and autoload share this exact guard.
        /// </summary>
        public static string LoadSaveRejection()
        {
            string gs = GameStateName();
            string scene = SceneName();
            string shownScene = string.IsNullOrEmpty(scene) ? "(unknown)" : scene;
            if (gs != "None")
                return "world.load is only allowed at the main menu (game state "
                    + (string.IsNullOrEmpty(gs) ? "(unknown)" : gs)
                    + ", scene " + shownScene + "); return to the main menu first";
            if (scene == "Base") return null;
            float t = 0f;
            try { t = Time.realtimeSinceStartup; } catch { }
            if (t > 180f && !string.IsNullOrEmpty(scene) && scene != "Splash") return null;
            return "world.load is waiting for the main menu (game state None, scene " + shownScene + ")";
        }

        /// <summary>
        /// Loads a save file. This is the same entry point the main menu's
        /// "load latest" uses (LoadHelper.LoadGame(path, stationName)); the
        /// `loadgame` console command takes a world id, not a save, so it is
        /// not used here. Refused with stable code `not-at-menu` unless we are
        /// at the main menu (see LoadSaveRejection).
        /// </summary>
        public static string LoadSave(string name)
        {
            if (string.IsNullOrEmpty(name)) throw new BenchError("bad-request", "world.load needs a save name");
            string blocked = LoadSaveRejection();
            if (blocked != null) throw new BenchError("not-at-menu", blocked);
            string path = ResolveSavePath(name, out string station);
            try
            {
                LoadHelper.LoadGame(path, station);
                return "loading " + path;
            }
            catch (Exception ex)
            {
                throw new BenchError("internal", "LoadHelper.LoadGame: " + ex.Message);
            }
        }

        private static string SavesDir()
        {
            return Path.Combine(
                Environment.GetFolderPath(Environment.SpecialFolder.MyDocuments),
                "My Games", "Stationeers", "saves");
        }

        /// <summary>
        /// Resolves a save name (a folder under saves/) or a path to the actual
        /// .save file the game expects.
        /// </summary>
        public static string ResolveSavePath(string name, out string station)
        {
            station = name;
            if (File.Exists(name))
            {
                station = Path.GetFileNameWithoutExtension(name);
                return name;
            }
            string dir = SavesDir();
            string folder = Path.Combine(dir, name);
            if (Directory.Exists(folder))
            {
                station = Path.GetFileName(folder);
                string direct = Path.Combine(folder, station + ".save");
                if (File.Exists(direct)) return direct;
                string manual = NewestSave(Path.Combine(folder, "manualsave"));
                if (manual != null) return manual;
                string any = NewestSave(folder);
                if (any != null) return any;
            }
            string candidate = Path.Combine(dir, name);
            if (File.Exists(candidate)) { station = Path.GetFileNameWithoutExtension(candidate); return candidate; }
            if (File.Exists(candidate + ".save")) { station = name; return candidate + ".save"; }
            throw new BenchError("bad-request", "no save \"" + name + "\" under " + dir);
        }

        private static string NewestSave(string dir)
        {
            if (!Directory.Exists(dir)) return null;
            string best = null;
            DateTime bestTime = DateTime.MinValue;
            foreach (var f in Directory.GetFiles(dir, "*.save", SearchOption.AllDirectories))
            {
                var t = File.GetLastWriteTimeUtc(f);
                if (t > bestTime) { bestTime = t; best = f; }
            }
            return best;
        }

        /// <summary>Lists the save folders under My Games/Stationeers/saves.</summary>
        public static JArray Saves()
        {
            var arr = new JArray();
            try
            {
                string dir = SavesDir();
                if (Directory.Exists(dir))
                {
                    var dirs = Directory.GetDirectories(dir);
                    Array.Sort(dirs, StringComparer.OrdinalIgnoreCase);
                    foreach (var d in dirs) arr.Add(Path.GetFileName(d));
                }
            }
            catch { }
            return arr;
        }

        // -- pause ------------------------------------------------------------

        private static MethodInfo _pauseToggle;
        private static bool _pauseToggleLooked;

        /// <summary>
        /// Pauses / resumes the world and returns the state actually reached.
        ///
        /// Uses the game's own pause toggle (InputSourceCode.PauseGameToggle),
        /// which also handles cursor / input state. That toggle only acts when
        /// there is no network client (single player, or a host with nobody
        /// connected); in multiplayer it silently does nothing. So after the
        /// toggle we re-read the game's pause flag and, when it did not change,
        /// fall back to WorldManager.SetGamePause directly (which leaves the
        /// game frozen but not operable through the pause menu). Callers get the
        /// real state so they can warn when a pause was requested but denied.
        /// </summary>
        public static bool Pause(bool on)
        {
            if (Paused() == on) return on;
            bool before = Paused();
            if (TryGamePause(on) && Paused() != before) return Paused();
            try { WorldManager.SetGamePause(on); }
            catch (Exception ex) { throw new BenchError("internal", "pause: " + ex.Message); }
            return Paused();
        }

        private static bool TryGamePause(bool on)
        {
            try
            {
                var inst = InputSourceCode.Instance;
                if (inst == null) return false;
                if (!_pauseToggleLooked)
                {
                    _pauseToggle = typeof(InputSourceCode).GetMethod(
                        "PauseGameToggle",
                        BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic);
                    _pauseToggleLooked = true;
                }
                if (_pauseToggle == null) return false;
                _pauseToggle.Invoke(inst, new object[] { on });
                return true;
            }
            catch { return false; }
        }

        /// <summary>Upper bound for `run`/`step` ticks, keeping one request from
        /// freezing the Unity main thread. 10000 ticks is 1.28M interpreter
        /// instructions; larger runs should be split by the caller.</summary>
        public const int MaxRunTicks = 10000;

        /// <summary>Advances the chip by `ticks` game ticks (128 instructions each).</summary>
        public static JObject Run(ChipHandle handle, int ticks)
        {
            var chip = handle.Chip;
            if (chip == null) throw new BenchError("no-chip", "selected holder is not a ProgrammableChip");
            if (ticks < 0 || ticks > MaxRunTicks)
                throw new BenchError("bad-request",
                    "ticks must be between 0 and " + MaxRunTicks + " (got " + ticks + ")");

            int done = 0;
            for (int i = 0; i < ticks; i++)
            {
                // An errored chip does not advance and re-runs the faulting
                // instruction every tick (repeating its side effects), so stop.
                if (ErrorOf(chip) != null) break;
                try { chip.Execute(128); }
                catch (Exception ex) { throw new BenchError("internal", "execute: " + ex.Message); }
                done++;
            }
            var o = new JObject { ["ticks"] = done };
            if (done != ticks) o["requestedTicks"] = ticks;
            try { o["line"] = GameApi.Num(chip.LineNumber); } catch { }
            var err = ErrorOf(chip);
            if (err != null) o["error"] = err;
            return o;
        }

        /// <summary>runTo executes one instruction at a time until the chip's
        /// LineNumber reaches `line`, so an editor can offer "run to cursor" in
        /// a single round trip instead of one round trip per instruction. It
        /// stops early on an error, or after `max` instructions, so a program
        /// that never reaches the line still returns. Like `trace`, this only
        /// moves the chip where the tool can drive it: a multiplayer client does
        /// not own the host's chip simulation, so stepping there does nothing.</summary>
        public static JObject RunTo(ChipHandle handle, int line, int max)
        {
            var chip = handle.Chip;
            if (chip == null) throw new BenchError("no-chip", "selected holder is not a ProgrammableChip");
            if (max < 1) max = 1;
            if (max > 100000) max = 100000;

            int steps = 0;
            for (int i = 0; i < max; i++)
            {
                int pc;
                try { pc = (int)chip.LineNumber; } catch { break; }
                if (pc == line) break;
                // An errored chip stops advancing, and re-running the faulting
                // instruction has side effects (measured: a StackUnderFlow on
                // `pop` kept decrementing the target register), so stop instead
                // of burning the whole budget.
                if (ErrorOf(chip) != null) break;
                try { chip.Execute(1); } catch { break; }
                steps++;
            }
            int final = -1;
            try { final = (int)chip.LineNumber; } catch { }
            var o = new JObject { ["steps"] = steps, ["line"] = final, ["reached"] = final == line };
            var err = ErrorOf(chip);
            if (err != null) o["error"] = err;
            return o;
        }

        /// <summary>setreg pokes a chip register (r0..r15, sp, ra) or a stack
        /// slot while the world is paused, so a watch panel can change a value
        /// in place. Note that a client's write only reaches the host's chip if
        /// the host runs the same program; the host is otherwise authoritative.</summary>
        public static JObject SetReg(ChipHandle handle, JToken reg, JToken stack, double value)
        {
            var chip = handle.Chip;
            if (chip == null) throw new BenchError("no-chip", "selected holder is not a ProgrammableChip");

            if (stack != null && stack.Type != JTokenType.Null)
            {
                int idx = (int)stack;
                var arr = FStack?.GetValue(chip) as double[];
                if (arr == null) throw new BenchError("internal", "chip has no stack array");
                if (idx < 0 || idx >= arr.Length) throw new BenchError("bad-request", "stack slot " + idx + " is out of range");
                arr[idx] = value;
                return new JObject { ["stack"] = idx, ["value"] = Num(value) };
            }

            var regs = ReadRegisters(chip);
            if (regs == null) throw new BenchError("internal", "cannot read the chip registers");
            string name = (reg == null || reg.Type == JTokenType.Null) ? "" : ((string)reg).Trim();
            string low = name.ToLowerInvariant();

            if (low == "sp" || low == "ra")
            {
                // sp / ra live inside _Registers, at the index the game keeps in
                // _StackPointerIndex / _ReturnAddressIndex (16 / 17 by default).
                // Write that slot -- never the index field itself: pointing it at
                // a user register makes the interpreter read sp out of r<N>
                // (measured: with the index at 5, `push` wrote stack[0] because
                // sp came from r5).
                var f = low == "sp" ? FSp : FRa;
                int idx = -1;
                if (f != null) { try { idx = Convert.ToInt32(f.GetValue(chip)); } catch { } }
                if (idx < 0 || idx >= regs.Length)
                    throw new BenchError("internal", "cannot locate " + low + " (index " + idx + ")");
                regs[idx] = value;
                return new JObject { ["reg"] = low, ["index"] = idx, ["value"] = Num(value) };
            }

            int slot = -1;
            if (low.Length >= 2 && low[0] == 'r' && int.TryParse(low.Substring(1), out slot) && slot >= 0 && slot <= 15)
            {
                if (slot >= regs.Length)
                    throw new BenchError("bad-request", "register " + name + " is not in the chip register file");
                regs[slot] = value;
                return new JObject { ["reg"] = low, ["value"] = Num(value) };
            }
            throw new BenchError("bad-request", "unknown register " + name + " (want r0..r15, sp or ra)");
        }

        private static int? IntField(FieldInfo f, object o)
        {
            if (f == null) return null;
            try { return (int)f.GetValue(o); } catch { return null; }
        }
    }
}
