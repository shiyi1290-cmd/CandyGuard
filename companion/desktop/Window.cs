using Microsoft.Web.WebView2.Core;
using Microsoft.Web.WebView2.WinForms;
using System;
using System.Drawing;
using System.IO;
using System.Reflection;
using System.Text;
using System.Text.RegularExpressions;
using System.Threading;
using System.Threading.Tasks;
using System.Windows.Forms;

[assembly: AssemblyTitle("CandyGuard")]
[assembly: AssemblyProduct("CandyGuard")]
[assembly: AssemblyVersion("3.2.4.0")]

namespace CandyGuardDesktop {
    internal static class Entry {
        [STAThread]
        static int Main(string[] args) {
            bool smoke = args.Length == 1 && args[0] == "--selftest";
            if (!smoke && (args.Length != 1 || args[0] != "--child")) return 11;
            try {
                // A session capability is never included in the process arguments.
                using (var input = new StreamReader(Console.OpenStandardInput(), new UTF8Encoding(false, true))) {
                    string address = input.ReadLine();
                    Uri url;
                    if (address == null || !Regex.IsMatch(address, @"\Ahttp://127\.0\.0\.1:[1-9][0-9]{0,4}/#[0-9a-f]{64}\z")
                        || !Uri.TryCreate(address, UriKind.Absolute, out url) || url.Port <= 0) return 12;

                    Application.EnableVisualStyles();
                    Application.SetCompatibleTextRenderingDefault(false);
                    Application.SetUnhandledExceptionMode(UnhandledExceptionMode.ThrowException);
                    using (var win = new WindowHost(url, smoke)) {
                        win.Launch(input);
                        Application.Run();
                        return win.ExitCode;
                    }
                }
            } catch (Exception) {
                // The host maps exit codes to sanitized messages, with no URIs or account data.
                return 13;
            }
        }
    }

    internal sealed class WindowHost : Form {
        readonly bool smoke;
        readonly Uri home;
        readonly WebView2 panel;
        readonly Label waiting;
        bool closing;
        bool loaded;
        bool userMaximized;
        public int ExitCode { get; private set; }

        public WindowHost(Uri address, bool selftest) {
            smoke = selftest;
            home = address;
            Text = "糖果守护 · CandyGuard 3.2.4";
            Icon = Icon.ExtractAssociatedIcon(Application.ExecutablePath);
            AutoScaleDimensions = new SizeF(96, 96);
            AutoScaleMode = AutoScaleMode.Dpi;
            BackColor = Color.FromArgb(244, 247, 245);
            StartPosition = FormStartPosition.CenterScreen;
            FormBorderStyle = FormBorderStyle.Sizable;
            MinimumSize = new Size(600, 460);
            ClientSize = new Size(1080, 755);
            if (smoke) ShowInTaskbar = false;
            panel = new WebView2 { Dock = DockStyle.Fill, DefaultBackgroundColor = BackColor };
            waiting = new Label {
                Dock = DockStyle.Fill, Text = "正在打开糖果守护…",
                TextAlign = ContentAlignment.MiddleCenter,
                ForeColor = Color.FromArgb(20, 90, 76), Font = new Font("Microsoft YaHei UI", 12)
            };
            Controls.Add(panel);
            Controls.Add(waiting);
            waiting.BringToFront();
        }

        public void Launch(StreamReader input) {
            // Explicit handles allow an offscreen WebView2 self-test without ever showing a window.
            var rootHandle = Handle;
            var panelHandle = panel.Handle;
            if (!smoke) {
                var work = Screen.FromHandle(rootHandle).WorkingArea;
                Size = new Size(Math.Min(Width, Math.Max(600, work.Width - 36)),
                                Math.Min(Height, Math.Max(460, work.Height - 42)));
                CenterToScreen();
                Show();
                var reader = new Thread(delegate() {
                    try {
                        while (true) {
                            string cmd = input.ReadLine();
                            if (cmd == null || cmd == "exit") break;
                            if (cmd == "open") BeginInvoke((Action)BringBack);
                        }
                    } catch (IOException) {
                    } catch (InvalidOperationException) {
                    } finally {
                        try { BeginInvoke((Action)delegate { Finish(0); }); } catch (InvalidOperationException) {}
                    }
                });
                reader.IsBackground = true;
                reader.Start();
            }
            BeginInvoke((Action)InitializePage);
        }

        protected override void OnResize(EventArgs e) {
            base.OnResize(e);
            if (WindowState != FormWindowState.Minimized)
                userMaximized = WindowState == FormWindowState.Maximized;
        }

        void BringBack() {
            if (smoke || closing) return;
            if (!Visible) Show();
            if (WindowState == FormWindowState.Minimized)
                WindowState = userMaximized ? FormWindowState.Maximized : FormWindowState.Normal;
            BringToFront();
            Activate();
        }

        protected override void OnFormClosing(FormClosingEventArgs e) {
            // Only this UI process exits. The independent tray owns the
            // worker and state, and will launch a fresh window when requested.
            closing = true;
            base.OnFormClosing(e);
        }

        protected override void OnFormClosed(FormClosedEventArgs e) {
            base.OnFormClosed(e);
            Application.ExitThread();
        }

        void Finish(int code) {
            if (closing) return;
            closing = true;
            ExitCode = code;
            Close();
        }

        bool Local(string value) {
            Uri target;
            return Uri.TryCreate(value, UriKind.Absolute, out target)
                && target.Scheme == Uri.UriSchemeHttp && target.Host == "127.0.0.1"
                && target.Port == home.Port && target.UserInfo.Length == 0;
        }

        async void InitializePage() {
            try {
                WatchStartup();
                string profile = smoke
                    ? Path.Combine(Path.GetTempPath(), "CandyGuard-UI-smoke-" + Guid.NewGuid().ToString("N"))
                    : Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "CandyGuard", "DesktopV3", "WebView2");
                Directory.CreateDirectory(profile);
                var environment = await CoreWebView2Environment.CreateAsync(null, profile,
                    new CoreWebView2EnvironmentOptions("--no-proxy-server --disable-background-networking"));
                if (closing) return;
                var options = environment.CreateCoreWebView2ControllerOptions();
                options.IsInPrivateModeEnabled = true;
                await panel.EnsureCoreWebView2Async(environment, options);
                if (closing) return;

                var core = panel.CoreWebView2;
                var prefs = core.Settings;
                prefs.AreDefaultContextMenusEnabled = false;
                prefs.IsStatusBarEnabled = false;
                prefs.IsWebMessageEnabled = false;
                prefs.AreHostObjectsAllowed = false;
                prefs.AreDevToolsEnabled = false;
                prefs.AreBrowserAcceleratorKeysEnabled = false;
                prefs.IsBuiltInErrorPageEnabled = false;
                prefs.IsGeneralAutofillEnabled = false;
                prefs.IsPasswordAutosaveEnabled = false;
                prefs.IsSwipeNavigationEnabled = false;
                panel.AllowExternalDrop = false;

                core.NavigationStarting += delegate(object sender, CoreWebView2NavigationStartingEventArgs e) {
                    Uri target;
                    if (!Local(e.Uri) || !Uri.TryCreate(e.Uri, UriKind.Absolute, out target)
                        || target.AbsolutePath != "/" || !String.IsNullOrEmpty(target.Query)) e.Cancel = true;
                };
                core.FrameNavigationStarting += delegate(object sender, CoreWebView2NavigationStartingEventArgs e) { e.Cancel = true; };
                core.NewWindowRequested += delegate(object sender, CoreWebView2NewWindowRequestedEventArgs e) { e.Handled = true; };
                core.DownloadStarting += delegate(object sender, CoreWebView2DownloadStartingEventArgs e) { e.Cancel = true; e.Handled = true; };
                core.PermissionRequested += delegate(object sender, CoreWebView2PermissionRequestedEventArgs e) {
                    e.State = CoreWebView2PermissionState.Deny;
                };
                core.AddWebResourceRequestedFilter("*", CoreWebView2WebResourceContext.All);
                core.WebResourceRequested += delegate(object sender, CoreWebView2WebResourceRequestedEventArgs e) {
                    if (!Local(e.Request.Uri))
                        e.Response = environment.CreateWebResourceResponse(null, 403, "Denied", "Cache-Control: no-store");
                };
                core.NavigationCompleted += delegate(object sender, CoreWebView2NavigationCompletedEventArgs e) {
                    if (closing || loaded) return;
                    if (!e.IsSuccess) { Finish(16); return; }
                    loaded = true;
                    waiting.Hide();
                    if (smoke) VerifyContent(core);
                };
                core.ProcessFailed += delegate(object sender, CoreWebView2ProcessFailedEventArgs e) {
                    if (e.ProcessFailedKind == CoreWebView2ProcessFailedKind.BrowserProcessExited
                        || e.ProcessFailedKind == CoreWebView2ProcessFailedKind.RenderProcessExited) Finish(17);
                };
                core.Navigate(home.AbsoluteUri);
            } catch (WebView2RuntimeNotFoundException) {
                Finish(14);
            } catch (Exception) {
                Finish(15);
            }
        }

        async void WatchStartup() {
            await Task.Delay(smoke ? 16000 : 30000);
            if (!closing && (!loaded || smoke)) Finish(18);
        }

        async void VerifyContent(CoreWebView2 core) {
            try {
                for (int i=0; i<42 && !closing; i++) {
                    string ready = await core.ExecuteScriptAsync(
                        "document.documentElement.dataset.ready==='true' && location.hash==='' && !!document.body && document.body.innerText.length>20");
                    if (ready == "true") { Finish(0); return; }
                    await Task.Delay(250);
                }
                Finish(19);
            } catch (Exception) { Finish(19); }
        }
    }
}
