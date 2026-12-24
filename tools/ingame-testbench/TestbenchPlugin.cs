// ic10go in-game testbench.
//
// A tiny local server for IC10 development. The ic10go toolchain
// (`ic10c testbench`) and the VSCode extension connect over NDJSON/TCP and ask
// the running game to:
//
//   * upload a compiled program to a chip,
//   * set / read device inputs and outputs,
//   * step the chip deterministically while the world is paused,
//   * read back registers, stack, program counter and device values.
//
// It uses one Harmony patch class (WriteTrace): a prefix/postfix pair on
// ILogicable.SetLogicValue that records device writes -- including writes made
// by an IC10 program's executed instructions, verified in game -- so a script's
// write-only logic (Setting/Color/Mode) can be compared between the original
// and a recompiled program. Nested override -> base calls are deduplicated so
// each logical write is recorded once.
// Everything else goes through the game's public API
// (ProgrammableChip.Execute / ReadMemory / SetSourceCode, ILogicable.SetLogicValue,
// CircuitHolders.AllCircuitHolders), with reflection only for the chip's private
// register/stack arrays. All game access happens on the Unity main thread.
//
// It is deliberately opt-in: it binds to 127.0.0.1 and does nothing until a
// client connects. A fixed test-bench save (d0 LED, d1 Logic Dial, d2 spare)
// is all the setup it needs.

using System;
using System.Collections.Generic;
using System.IO;
using System.Reflection;
using Newtonsoft.Json.Linq;
using UnityEngine;

namespace Ic10Go.Testbench
{
    /// <summary>
    /// Entry point. StationeersLaunchPad instantiates the MonoBehaviour and
    /// calls OnLoaded; Awake is the fallback for any loader that only adds the
    /// component. OnLoaded must take a parameter or LaunchPad discards it.
    /// </summary>
    public sealed class TestbenchPlugin : MonoBehaviour
    {
        public const string ModId = "ic10go-testbench";
        public const string ModName = "ic10go testbench";
        public const string ModVersion = "0.5.14";

        private static bool _initialized;

        private sealed class DeferredAction
        {
            public float Due;
            public Action Run;
        }

        private readonly Queue<Action> _main = new Queue<Action>();
        private readonly List<DeferredAction> _deferred = new List<DeferredAction>();
        private BenchServer _server;
        private TestbenchConfig _config;
        private float _watchNext;
        private bool _pausedByUs;
        private int _hudErrors;
        private bool _autoloadDone;
        private float _autoloadNext = 3f;

        public void OnLoaded(List<Assembly> assemblies) => Initialize("OnLoaded (StationeersLaunchPad)");

        private void Awake() => Initialize("Awake");

        private void Initialize(string entryPoint)
        {
            if (_initialized) return;
            _initialized = true;
            Debug.Log("[" + ModId + "] " + ModName + " starting through " + entryPoint);
            try
            {
                DontDestroyOnLoad(gameObject);
                var cfg = TestbenchConfig.Load();
                _config = cfg;
                _autoloadNext = Mathf.Max(5f, cfg.AutoloadDelay);
                _server = new BenchServer(cfg.Host, cfg.Port, this);
                _server.Start();
                Debug.Log("[" + ModId + "] listening on " + cfg.Host + ":" + cfg.Port);
                try
                {
                    UnityEngine.Debug.Log("[" + ModId + "] device-write trace: " + WriteTrace.Install());
                }
                catch (Exception hex)
                {
                    UnityEngine.Debug.LogError("[" + ModId + "] failed to install the device-write trace: " + hex);
                }
                if (!string.IsNullOrEmpty(cfg.Autoload))
                    Debug.Log("[" + ModId + "] will autoload save \"" + cfg.Autoload + "\" at the main menu");
            }
            catch (Exception ex)
            {
                Debug.LogError("[" + ModId + "] failed to start: " + ex);
            }
        }

        /// <summary>Runs action on the Unity main thread (next Update).</summary>
        public void RunOnMain(Action action)
        {
            lock (_main) _main.Enqueue(action);
        }

        /// <summary>Main-thread execution of a command; used by BenchServer.</summary>
        public JObject Dispatch(string cmd, JObject args)
        {
            return BenchCommands.Execute(cmd, args, this);
        }

        /// <summary>
        /// Main-thread dispatch with a completion callback. Commands that can
        /// finish synchronously call back immediately; client-mode `push` waits
        /// for the host through RunAfter so the Unity main thread is never
        /// blocked by Thread.Sleep.
        /// </summary>
        public void Dispatch(string cmd, JObject args, Action<JObject, Exception> complete)
        {
            try
            {
                if (BenchCommands.TryDispatchAsync(cmd, args, this, complete)) return;
                complete(BenchCommands.Execute(cmd, args, this), null);
            }
            catch (BenchError e)
            {
                complete(null, e);
            }
            catch (Exception e)
            {
                Debug.LogError("[" + ModId + "] " + cmd + " threw: " + e);
                complete(null, new BenchError("internal", e.Message));
            }
        }

        /// <summary>
        /// Schedules an action on the Unity main thread after `seconds` of
        /// realtime, without blocking Update. Used by deferred client push.
        /// </summary>
        public void RunAfter(float seconds, Action action)
        {
            lock (_main)
            {
                _deferred.Add(new DeferredAction
                {
                    Due = Time.realtimeSinceStartup + seconds,
                    Run = action,
                });
            }
        }

        internal void SetPausedByUs(bool value) => _pausedByUs = value;

        internal bool PausedByUs => _pausedByUs;

        private void Update()
        {
            // Game work only ever happens here.
            while (true)
            {
                Action next;
                lock (_main)
                {
                    if (_main.Count == 0) break;
                    next = _main.Dequeue();
                }
                try { next(); }
                catch (Exception ex) { Debug.LogError("[" + ModId + "] main-thread action failed: " + ex); }
            }

            // Deferred command continuations (client-mode push waits for the
            // host while the game keeps ticking normally).
            while (true)
            {
                Action due = null;
                lock (_main)
                {
                    float now = Time.realtimeSinceStartup;
                    for (int i = 0; i < _deferred.Count; i++)
                    {
                        if (_deferred[i].Due <= now)
                        {
                            due = _deferred[i].Run;
                            _deferred.RemoveAt(i);
                            break;
                        }
                    }
                }
                if (due == null) break;
                try { due(); }
                catch (Exception ex) { Debug.LogError("[" + ModId + "] deferred action failed: " + ex); }
            }

            // HUD keys (process-local; see Hud.cs): F8 toggles, F9 clears target.
            if (Input.GetKeyDown(KeyCode.F8)) Hud.Toggle();
            if (Input.GetKeyDown(KeyCode.F9)) Hud.Clear();

            // Live state push for `watch`.
            if (_server != null && BenchCommands.Watching)
            {
                float interval = BenchCommands.WatchIntervalMs / 1000f;
                if (Time.realtimeSinceStartup >= _watchNext)
                {
                    _watchNext = Time.realtimeSinceStartup + Mathf.Max(0.05f, interval);
                    try { _server.Broadcast(BenchCommands.BuildStateEvent(this)); }
                    catch (Exception ex) { Debug.LogError("[" + ModId + "] watch failed: " + ex); }
                }
            }

            // Optional autoload of a configured save. Loading during
            // GameManager.Start crashes the game, so wait until the main menu
            // scene (Base) is actually up, then load exactly once.
            if (_config != null && !string.IsNullOrEmpty(_config.Autoload) && !_autoloadDone)
            {
                if (Time.realtimeSinceStartup >= _autoloadNext)
                {
                    string gs = GameApi.GameStateName();
                    string scene = GameApi.SceneName();
                    if (gs == "Running" || gs == "Joining" || gs == "Waiting" || gs == "Paused" || gs == "Loading")
                    {
                        _autoloadDone = true;
                        Debug.Log("[" + ModId + "] autoload: world active (" + gs + "), done");
                    }
                    else if (gs == "None")
                    {
                        // Same guard as world.load/LoadSave, so autoload and
                        // explicit loads can never race the world transition.
                        string blocked = GameApi.LoadSaveRejection();
                        if (blocked == null)
                        {
                            _autoloadDone = true;
                            Debug.Log("[" + ModId + "] autoload (scene=" + scene + " t=" + Time.realtimeSinceStartup.ToString("0") + "): " + _config.Autoload);
                            try { Debug.Log("[" + ModId + "] load -> " + GameApi.LoadSave(_config.Autoload)); }
                            catch (Exception ex) { Debug.LogError("[" + ModId + "] autoload failed: " + ex); }
                        }
                        else
                        {
                            Debug.Log("[" + ModId + "] autoload waiting (" + blocked + ", t=" + Time.realtimeSinceStartup.ToString("0") + ")");
                            _autoloadNext = Time.realtimeSinceStartup + 5f;
                        }
                    }
                }
            }
        }

        private void OnDestroy()
        {
            if (_server != null) _server.Stop();
        }

        private void OnGUI()
        {
            try
            {
                Hud.Draw();
                _hudErrors = 0;
            }
            catch (Exception ex)
            {
                // A drawing bug must never flood the log or break the frame
                // (a bad format string once produced 26k lines/session).
                if (++_hudErrors == 1) Debug.LogError("[" + ModId + "] hud error: " + ex);
                if (_hudErrors >= 30)
                {
                    Hud.Enabled = false;
                    Debug.LogError("[" + ModId + "] hud disabled after repeated errors");
                }
            }
        }
    }

    /// <summary>Server settings, read from the ic10go user folder.</summary>
    internal sealed class TestbenchConfig
    {
        public string Host = "127.0.0.1";
        public int Port = 7800;
        public string Autoload = "";
        public int AutoloadDelay = 90;

        public static TestbenchConfig Load()
        {
            var cfg = new TestbenchConfig();
            try
            {
                string file = Path.Combine(OutputFolder(), "testbench.json");
                if (File.Exists(file))
                {
                    var o = JObject.Parse(File.ReadAllText(file));
                    if (o["host"] != null) cfg.Host = (string)o["host"];
                    if (o["port"] != null) cfg.Port = (int)o["port"];
                    if (o["autoload"] != null) cfg.Autoload = (string)o["autoload"];
                    if (o["autoloadDelay"] != null) cfg.AutoloadDelay = (int)o["autoloadDelay"];
                }
            }
            catch (Exception ex)
            {
                Debug.LogError("[" + TestbenchPlugin.ModId + "] bad testbench.json, using defaults: " + ex.Message);
            }
            return cfg;
        }

        /// <summary>My Games/Stationeers/ic10go, the same folder the exporter writes to.</summary>
        public static string OutputFolder()
        {
            string docs = Environment.GetFolderPath(Environment.SpecialFolder.MyDocuments);
            return Path.Combine(docs, "My Games", "Stationeers", "ic10go");
        }
    }
}
