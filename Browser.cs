using System;
using System.Linq;
using System.Threading.Tasks;
using Microsoft.Web.WebView2.Core;
using Windows.Storage;
using Windows.UI.Xaml;
using Windows.UI.Xaml.Controls;
using WebView = Microsoft.UI.Xaml.Controls.WebView2;

namespace TailBrowser {
    sealed class Browser : Page {
        sealed class Tab {
            public WebView View;
            public string Address;
            public string Status = "";
            public string PrivateOrigin;
            public long Generation;
            public bool Failed;
        }

        readonly Tab direct = new Tab { Address = "https://okko.ru/" };
        readonly Tab tunnel = new Tab { Address = "https://www.youtube.com/" };
        readonly TextBox address = new TextBox { PlaceholderText = "https://…" };
        readonly PasswordBox key = new PasswordBox { PlaceholderText = "Одноразовый ключ (первый вход)", Width = 290 };
        readonly TextBox exit = new TextBox { PlaceholderText = "IP Exit Node • 100.x.y.z", Width = 230 };
        readonly Button connect = new Button { Content = "Подключить Tailscale" };
        readonly Button open = new Button { Content = "Открыть" };
        readonly Button directTab = new Button();
        readonly Button tunnelTab = new Button();
        readonly Button network = new Button { Content = "Exit Node" };
        readonly Button repair = new Button { Content = "Восстановить Tailscale", Visibility = Visibility.Collapsed };
        readonly TextBlock status = new TextBlock { TextWrapping = TextWrapping.Wrap };
        readonly StackPanel setup = Row();
        readonly StackPanel toolbar = new StackPanel { Spacing = 6, Padding = new Thickness(12) };
        readonly Grid layout = new Grid();
        Tab active;
        bool connected, hasExit;
        string activeExit;
        long tunnelGeneration;

        static StackPanel Row() => new StackPanel { Orientation = Orientation.Horizontal, Spacing = 8 };

        public Browser() {
            var tabs = Row();
            var youtube = new Button { Content = "YouTube через Tailscale" };
            var okko = new Button { Content = "Okko напрямую" };
            tabs.Children.Add(directTab);
            tabs.Children.Add(tunnelTab);
            tabs.Children.Add(youtube);
            tabs.Children.Add(okko);
            tabs.Children.Add(network);
            tabs.Children.Add(repair);
            setup.Children.Add(key);
            setup.Children.Add(exit);
            setup.Children.Add(connect);
            var bar = new Grid { ColumnSpacing = 8 };
            bar.ColumnDefinitions.Add(new ColumnDefinition());
            bar.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
            Grid.SetColumn(open, 1);
            bar.Children.Add(address);
            bar.Children.Add(open);
            toolbar.Children.Add(new ScrollViewer {
                Content = tabs,
                HorizontalScrollMode = ScrollMode.Enabled,
                HorizontalScrollBarVisibility = ScrollBarVisibility.Auto,
                VerticalScrollMode = ScrollMode.Disabled,
                VerticalScrollBarVisibility = ScrollBarVisibility.Disabled
            });
            toolbar.Children.Add(setup);
            toolbar.Children.Add(bar);
            toolbar.Children.Add(status);
            layout.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
            layout.RowDefinitions.Add(new RowDefinition());
            layout.Children.Add(toolbar);
            Content = layout;

            var settings = ApplicationData.Current.LocalSettings.Values;
            if (settings.ContainsKey("exit")) exit.Text = settings["exit"] as string ?? "";
            Select(direct);
            directTab.Click += (s, e) => Select(direct);
            tunnelTab.Click += (s, e) => Select(tunnel);
            network.Click += (s, e) => {
                Select(tunnel);
                setup.Visibility = Visibility.Visible;
            };
            okko.Click += async (s, e) => await Shortcut(direct, "https://okko.ru/");
            youtube.Click += async (s, e) => await Shortcut(tunnel, "https://www.youtube.com/");
            connect.Click += async (s, e) => await ConnectNode();
            repair.Click += async (s, e) => await RepairTunnel();
            Loaded += async (s, e) => {
                if (!connected && settings.ContainsKey("registered")) await ConnectNode();
            };
            open.Click += async (s, e) => await Navigate();
            address.KeyDown += async (s, e) => {
                if (e.Key == Windows.System.VirtualKey.Enter) await Navigate();
            };
        }

        void Select(Tab tab) {
            if (active == tab) return;
            if (active != null) {
                active.Address = address.Text;
                if (active.View != null) {
                    active.View.Visibility = Visibility.Collapsed;
                    if (!active.Failed && active.View.CoreWebView2 != null)
                        active.View.CoreWebView2.IsMuted = true;
                }
            }
            active = tab;
            if (tab.View != null) {
                tab.View.Visibility = Visibility.Visible;
                if (!tab.Failed && tab.View.CoreWebView2 != null)
                    tab.View.CoreWebView2.IsMuted = false;
            }
            directTab.Content = tab == direct ? "● Напрямую" : "Напрямую";
            tunnelTab.Content = tab == tunnel ? "● Tailscale" : "Tailscale";
            address.Text = tab.Address;
            status.Text = tab.Status;
            setup.Visibility = tab == tunnel && !hasExit ? Visibility.Visible : Visibility.Collapsed;
            repair.Visibility = tab == tunnel && connected ? Visibility.Visible : Visibility.Collapsed;
        }

        void Report(Tab tab, string message) {
            tab.Status = message;
            if (active == tab) status.Text = message;
        }

        async Task Shortcut(Tab tab, string url) {
            if (!open.IsEnabled) return;
            Select(tab);
            address.Text = url;
            await Navigate();
        }

        async Task RepairTunnel() {
            if (!connected || !connect.IsEnabled) return;
            repair.IsEnabled = connect.IsEnabled = false;
            Report(tunnel, "Восстанавливаю соединение Tailscale…");
            try {
                string error = await Task.Run(Bridge.Repair);
                Report(tunnel, error.Length > 0 ? error :
                    (hasExit ? "Exit Node отвечает. " : "Соединения Tailscale обновлены. ") +
                    "Если страница не загрузилась, нажмите «Открыть».");
            } catch (Exception ex) { Report(tunnel, ex.Message); }
            finally { repair.IsEnabled = connect.IsEnabled = true; }
        }

        async Task ConnectNode() {
            if (!connect.IsEnabled || (connected && !open.IsEnabled)) return;
            connect.IsEnabled = key.IsEnabled = exit.IsEnabled = false;
            string ip = exit.Text.Trim();
            var secret = Bridge.Utf8(key.Password);
            key.Password = "";
            try {
                connected = hasExit = false;
                tunnelGeneration = 0;
                repair.Visibility = Visibility.Collapsed;
                if (tunnel.View != null) {
                    layout.Children.Remove(tunnel.View);
                    tunnel.View.Close();
                    tunnel.View = null;
                }
                var path = ApplicationData.Current.LocalFolder.Path;
                Report(tunnel, "Подключение…");
                long generation = 0;
                string error = await Task.Run(() => Bridge.Connect(path, secret, ip, out generation));
                if (error.Length != 0) { Report(tunnel, error); return; }
                var settings = ApplicationData.Current.LocalSettings.Values;
                settings["registered"] = true;
                settings["exit"] = ip;
                activeExit = ip;
                hasExit = ip.Length > 0;
                tunnelGeneration = generation;
                connected = true;
                if (active == tunnel) repair.Visibility = Visibility.Visible;
                setup.Visibility = !hasExit && active == tunnel ? Visibility.Visible : Visibility.Collapsed;
                key.Visibility = Visibility.Collapsed;
                Report(tunnel, hasExit ? "Подключено через " + ip + ". Нажмите «Открыть»." :
                    "Подключено только к tailnet. Для YouTube укажите Exit Node и подключитесь снова.");
            } catch (Exception ex) { Report(tunnel, ex.Message); }
            finally {
                Array.Clear(secret, 0, secret.Length);
                connect.IsEnabled = key.IsEnabled = exit.IsEnabled = true;
            }
        }

        static bool IsTailHost(Uri uri) {
            if (uri.Host.EndsWith(".ts.net", StringComparison.OrdinalIgnoreCase)) return true;
            if (!System.Net.IPAddress.TryParse(uri.DnsSafeHost, out var ip)) return false;
            byte[] b = ip.GetAddressBytes();
            return b.Length == 4 ? b[0] == 100 && b[1] >= 64 && b[1] <= 127 :
                b.Take(6).SequenceEqual(new byte[] { 0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0 });
        }

        static bool Valid(Uri uri) =>
            (uri.Scheme == "https" || uri.Scheme == "http") && uri.UserInfo.Length == 0;

        async Task Navigate() {
            if (!open.IsEnabled) return;
            var tab = active;
            if (!Uri.TryCreate(address.Text.Trim(), UriKind.Absolute, out var target) || !Valid(target)) {
                Report(tab, "Введите полный адрес http:// или https://"); return;
            }
            bool local = IsTailHost(target);
            if (tab == direct && local) { Report(tab, "Используйте вкладку Tailscale"); return; }
            if (tab == tunnel && (!connected || (!local && !hasExit))) {
                setup.Visibility = Visibility.Visible;
                if (connect.IsEnabled)
                    Report(tab, "Подключите Tailscale. Для публичных сайтов нужен IP Exit Node.");
                return;
            }
            open.IsEnabled = false;
            try {
                string origin = local ? target.GetLeftPart(UriPartial.Authority) : null;
                long generation = tab == tunnel ? tunnelGeneration : 0;
                if (tab.View == null || tab.Failed || tab.PrivateOrigin != origin || tab.Generation != generation) {
                    if (tab.View != null) {
                        layout.Children.Remove(tab.View);
                        tab.View.Close();
                    }
                    tab.PrivateOrigin = origin;
                    tab.Generation = generation;
                    tab.Failed = true;
                    tab.View = new WebView();
                    Grid.SetRow(tab.View, 1);
                    layout.Children.Add(tab.View);
                    await tab.View.EnsureCoreWebView2Async();
                    await Configure(tab, tab.View.CoreWebView2, origin, generation);
                    tab.Failed = false;
                }
                Report(tab, tab == direct ? "Напрямую" : local ? "Внутри tailnet" : "Exit Node " + activeExit);
                tab.View.CoreWebView2.Navigate(target.AbsoluteUri);
            } catch (Exception ex) { Report(tab, ex.Message); }
            finally { open.IsEnabled = true; }
        }

        async Task Configure(Tab tab, CoreWebView2 core, string origin, long generation) {
            core.NewWindowRequested += (s, e) => { e.Handled = true; };
            core.NavigationStarting += (s, e) => {
                if (!Uri.TryCreate(e.Uri, UriKind.Absolute, out var u) || !Valid(u) ||
                    (origin != null ? u.GetLeftPart(UriPartial.Authority) != origin : IsTailHost(u))) {
                    e.Cancel = true;
                    Report(tab, "Откройте другой узел через адресную строку");
                } else {
                    tab.Address = e.Uri;
                    if (active == tab) address.Text = e.Uri;
                }
            };
            if (tab == tunnel) {
                // Service/shared worker filters are profile-wide and could capture
                // Okko requests from the direct tab. Intercept this document only.
                try {
                    await core.CallDevToolsProtocolMethodAsync("Network.enable", "{}");
                    await core.CallDevToolsProtocolMethodAsync("Network.setBypassServiceWorker", "{\"bypass\":true}");
                    await core.CallDevToolsProtocolMethodAsync("Network.setCacheDisabled", "{\"cacheDisabled\":true}");
                } catch (Exception ex) {
                    throw new InvalidOperationException("Не удалось настроить сеть WebView2 для Tailscale. " + ex.Message, ex);
                }
                foreach (string filter in new[] { "https://*", "http://*" })
                    core.AddWebResourceRequestedFilter(filter, CoreWebView2WebResourceContext.All,
                        CoreWebView2WebResourceRequestSourceKinds.Document);
                var owner = tab.View;
                core.WebResourceRequested += (s, e) => Bridge.Forward(core, e, origin, generation,
                    () => tab.View == owner && tunnelGeneration == generation, msg => Report(tab, msg));
            }
            core.IsMuted = tab != active;
            core.ContainsFullScreenElementChanged += (s, e) => {
                if (active == tab)
                    toolbar.Visibility = core.ContainsFullScreenElement ? Visibility.Collapsed : Visibility.Visible;
            };
            core.ProcessFailed += (s, e) => {
                tab.Failed = true;
                if (active == tab) toolbar.Visibility = Visibility.Visible;
                Report(tab, "Сбой WebView. Нажмите «Открыть» для перезапуска.");
            };
        }
    }
}
