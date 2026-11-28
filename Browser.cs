using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Runtime.InteropServices;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using Microsoft.Web.WebView2.Core;
using Newtonsoft.Json;
using Windows.Storage;
using Windows.UI.Xaml;
using Windows.UI.Xaml.Controls;
using WebView = Microsoft.UI.Xaml.Controls.WebView2;

namespace TailBrowser {
    sealed class Browser : Page {
        readonly TextBox address = new TextBox { Header = "Адрес", PlaceholderText = "https://…" };
        readonly PasswordBox key = new PasswordBox { Header = "Одноразовый ключ Tailscale (первый вход)" };
        readonly Button connect = new Button { Content = "Подключить Tailscale" };
        readonly Button open = new Button { Content = "Открыть" };
        readonly TextBlock status = new TextBlock { TextWrapping = TextWrapping.Wrap };
        readonly Grid layout = new Grid();
        readonly SemaphoreSlim transfers = new SemaphoreSlim(2);
        WebView view;
        bool connected;

        [DllImport("tailbridge.dll", CallingConvention = CallingConvention.Cdecl)]
        static extern IntPtr Connect(byte[] dir, byte[] authKey);
        [DllImport("tailbridge.dll", CallingConvention = CallingConvention.Cdecl)]
        static extern IntPtr Fetch(byte[] request);
        [DllImport("tailbridge.dll", CallingConvention = CallingConvention.Cdecl)]
        static extern void Release(IntPtr result);

        static byte[] Utf8(string value) => Encoding.UTF8.GetBytes(value + "\0");
        static string TakeString(IntPtr ptr) {
            try {
                int length = 0;
                while (Marshal.ReadByte(ptr, length) != 0) length++;
                var bytes = new byte[length];
                Marshal.Copy(ptr, bytes, 0, length);
                return Encoding.UTF8.GetString(bytes);
            } finally { Release(ptr); }
        }

        public Browser() {
            var toolbar = new StackPanel { Spacing = 4 };
            toolbar.Children.Add(key);
            toolbar.Children.Add(connect);
            toolbar.Children.Add(address);
            toolbar.Children.Add(open);
            toolbar.Children.Add(status);
            layout.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
            layout.RowDefinitions.Add(new RowDefinition());
            layout.Children.Add(toolbar);
            Content = layout;
            connect.Click += async (s, e) => await ConnectNode();
            Loaded += async (s, e) => {
                if (!connected && ApplicationData.Current.LocalSettings.Values.ContainsKey("registered")) await ConnectNode();
            };
            open.Click += async (s, e) => await Navigate();
            address.KeyDown += async (s, e) => {
                if (e.Key == Windows.System.VirtualKey.Enter && open.IsEnabled) await Navigate();
            };
        }

        async Task ConnectNode() {
            if (!connect.IsEnabled) return;
            connect.IsEnabled = false;
            var secret = Utf8(key.Password);
            key.Password = "";
            try {
                var path = Utf8(ApplicationData.Current.LocalFolder.Path);
                status.Text = "Подключение…";
                string error = await Task.Run(() => TakeString(Connect(path, secret)));
                connected = error.Length == 0;
                status.Text = connected ? "Tailscale подключён" : error;
                if (connected) {
                    ApplicationData.Current.LocalSettings.Values["registered"] = true;
                    key.Visibility = connect.Visibility = Visibility.Collapsed;
                }
            } catch (Exception ex) { status.Text = ex.Message; }
            finally { Array.Clear(secret, 0, secret.Length); connect.IsEnabled = true; }
        }

        static bool IsTailHost(Uri uri) {
            if (uri.Host.EndsWith(".ts.net", StringComparison.OrdinalIgnoreCase)) return true;
            if (!System.Net.IPAddress.TryParse(uri.DnsSafeHost, out var ip)) return false;
            byte[] b = ip.GetAddressBytes();
            return b.Length == 4 ? b[0] == 100 && b[1] >= 64 && b[1] <= 127 :
                b.Take(6).SequenceEqual(new byte[] { 0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0 });
        }

        async Task Navigate() {
            if (!Uri.TryCreate(address.Text.Trim(), UriKind.Absolute, out var target)
                || (target.Scheme != "https" && target.Scheme != "http") || target.UserInfo.Length > 0) {
                status.Text = "Введите полный адрес http:// или https://"; return;
            }
            bool useTunnel = IsTailHost(target);
            if (useTunnel && !connected) { status.Text = "Сначала подключите Tailscale"; return; }
            open.IsEnabled = false;
            try {
                if (view != null) { layout.Children.Remove(view); view.Close(); }
                view = new WebView();
                Grid.SetRow(view, 1);
                layout.Children.Add(view);
                await view.EnsureCoreWebView2Async();
                var core = view.CoreWebView2;
                string origin = target.GetLeftPart(UriPartial.Authority);
                core.NewWindowRequested += (s, e) => { e.Handled = true; };
                core.NavigationStarting += (s, e) => {
                    if (!Uri.TryCreate(e.Uri, UriKind.Absolute, out var u) ||
                        (u.Scheme != "http" && u.Scheme != "https") ||
                        (useTunnel ? u.GetLeftPart(UriPartial.Authority) != origin : IsTailHost(u))) {
                        e.Cancel = true;
                        status.Text = "Откройте другой узел через адресную строку";
                    } else { address.Text = e.Uri; }
                };
                if (useTunnel) {
                    core.AddWebResourceRequestedFilter("*", CoreWebView2WebResourceContext.All);
                    core.WebResourceRequested += (s, e) => Forward(core, e, origin);
                }
                core.ProcessFailed += (s, e) => { status.Text = "Сбой WebView. Нажмите «Открыть» для перезапуска."; };
                status.Text = useTunnel ? "Через Tailscale" : "Прямое подключение";
                view.Source = target;
            } catch (Exception ex) { status.Text = ex.Message; }
            finally { open.IsEnabled = true; }
        }

        sealed class Reply {
            public int Status;
            public Dictionary<string, string[]> Headers;
            public byte[] Body;
            public string Error;
        }

        async void Forward(CoreWebView2 core, CoreWebView2WebResourceRequestedEventArgs e, string origin) {
            var pending = e.GetDeferral();
            var environment = core.Environment;
            await transfers.WaitAsync();
            try {
                var req = e.Request;
                if (new Uri(req.Uri).GetLeftPart(UriPartial.Authority) != origin)
                    throw new IOException("Внешний ресурс заблокирован");
                byte[] body = null;
                if (req.Content != null) {
                    using (var input = req.Content.AsStreamForRead())
                    using (var buffer = new MemoryStream()) {
                        var chunk = new byte[8192];
                        int read;
                        while ((read = await input.ReadAsync(chunk, 0, chunk.Length)) > 0) {
                            if (buffer.Length + read > 1024 * 1024) throw new IOException("Запрос больше 1 МиБ");
                            buffer.Write(chunk, 0, read);
                        }
                        body = buffer.ToArray();
                    }
                }
                var headers = req.Headers.Where(h => !h.Key.Equals("Accept-Encoding", StringComparison.OrdinalIgnoreCase))
                    .ToDictionary(h => h.Key, h => h.Value);
                var payload = new { Method = req.Method, URL = req.Uri, Headers = headers, Body = body };
                var reply = await Task.Run(() => JsonConvert.DeserializeObject<Reply>(
                    TakeString(Fetch(Utf8(JsonConvert.SerializeObject(payload))))));
                if (reply.Error != null) throw new IOException(reply.Error);
                var lines = reply.Headers.SelectMany(h => h.Value.Select(v => h.Key + ": " + v));
                e.Response = environment.CreateWebResourceResponse(
                    new MemoryStream(reply.Body).AsRandomAccessStream(), reply.Status, "Response", string.Join("\r\n", lines));
            } catch (Exception ex) {
                e.Response = environment.CreateWebResourceResponse(
                    new MemoryStream(Encoding.UTF8.GetBytes(ex.Message)).AsRandomAccessStream(),
                    502, "Tunnel error", "Content-Type: text/plain; charset=utf-8");
            } finally { transfers.Release(); pending.Complete(); }
        }
    }
}
