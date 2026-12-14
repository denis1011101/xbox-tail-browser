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

namespace TailBrowser {
    static class Bridge {
        static readonly SemaphoreSlim transfers = new SemaphoreSlim(4);
        static readonly SemaphoreSlim mediaTransfers = new SemaphoreSlim(2);

        [DllImport("tailbridge.dll", CallingConvention = CallingConvention.Cdecl)]
        static extern IntPtr ConnectV3(byte[] dir, byte[] authKey, byte[] exitIP, out long generation);
        [DllImport("tailbridge.dll", CallingConvention = CallingConvention.Cdecl)]
        static extern IntPtr RepairTunnel();
        [DllImport("tailbridge.dll", CallingConvention = CallingConvention.Cdecl)]
        static extern IntPtr FetchV2(byte[] request, out IntPtr body, out int length);
        [DllImport("tailbridge.dll", CallingConvention = CallingConvention.Cdecl)]
        static extern void Release(IntPtr result);

        public static byte[] Utf8(string value) => Encoding.UTF8.GetBytes(value + "\0");
        public static string Connect(string path, byte[] key, string ip, out long generation) =>
            TakeString(ConnectV3(Utf8(path), key, Utf8(ip), out generation));
        public static string Repair() => TakeString(RepairTunnel());

        static string TakeString(IntPtr ptr) {
            if (ptr == IntPtr.Zero) throw new IOException("Нет ответа от tailbridge.dll");
            try {
                int length = 0;
                while (Marshal.ReadByte(ptr, length) != 0) length++;
                var bytes = new byte[length];
                Marshal.Copy(ptr, bytes, 0, length);
                return Encoding.UTF8.GetString(bytes);
            } finally { Release(ptr); }
        }

        sealed class Reply {
            public int Status { get; set; }
            public Dictionary<string, string[]> Headers { get; set; }
            public string Error { get; set; }
            public byte[] Body { get; set; }
        }

        static Reply Fetch(object payload) {
            var ptr = FetchV2(Utf8(JsonConvert.SerializeObject(payload)), out var body, out var length);
            try {
                var reply = JsonConvert.DeserializeObject<Reply>(TakeString(ptr));
                if (reply == null) throw new IOException("Пустой ответ от tailbridge.dll");
                if (!string.IsNullOrEmpty(reply.Error)) throw new IOException(reply.Error);
                if (reply.Headers == null || length < 0 || (length != 0 && body == IntPtr.Zero))
                    throw new IOException("Некорректный ответ от tailbridge.dll");
                reply.Body = new byte[length];
                if (length != 0) Marshal.Copy(body, reply.Body, 0, length);
                return reply;
            } finally { if (body != IntPtr.Zero) Release(body); }
        }

        public static async void Forward(CoreWebView2 core, CoreWebView2WebResourceRequestedEventArgs e,
            string origin, long generation, Func<bool> current, Action<string> report) {
            // A renderer can exit while setting the response or completing the deferral.
            try {
                var pending = e.GetDeferral();
                try {
                    await Respond(core, e, origin, generation, current, report);
                } finally { pending.Complete(); }
            } catch (Exception ex) {
                if (current()) report("Сбой WebView2 при передаче ответа. " + ex.Message);
            }
        }

        static async Task Respond(CoreWebView2 core, CoreWebView2WebResourceRequestedEventArgs e,
            string origin, long generation, Func<bool> current, Action<string> report) {
            var environment = core.Environment;
            var media = e.ResourceContext == CoreWebView2WebResourceContext.Media ||
                e.Request.Headers.Contains("Range");
            var slots = media ? mediaTransfers : transfers;
            await slots.WaitAsync();
            try {
                if (!current()) return;
                var req = e.Request;
                if (origin != null && new Uri(req.Uri).GetLeftPart(UriPartial.Authority) != origin)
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
                if (!current()) return;
                var headers = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
                foreach (var header in req.Headers) headers[header.Key] = header.Value;
                var payload = new {
                    Method = req.Method,
                    URL = req.Uri,
                    Headers = headers,
                    Body = body,
                    Private = origin != null,
                    Generation = generation
                };
                var reply = await Task.Run(() => Fetch(payload));
                if (!current()) return;
                var lines = reply.Headers.SelectMany(h => h.Value.Select(v => h.Key + ": " + v));
                e.Response = environment.CreateWebResourceResponse(
                    new MemoryStream(reply.Body).AsRandomAccessStream(), reply.Status, "Response", string.Join("\r\n", lines));
            } catch (Exception ex) {
                if (!current()) return;
                if (e.ResourceContext == CoreWebView2WebResourceContext.Document || media) report(ex.Message);
                e.Response = environment.CreateWebResourceResponse(
                    new MemoryStream(Encoding.UTF8.GetBytes(ex.Message)).AsRandomAccessStream(),
                    502, "Tunnel error", "Content-Type: text/plain; charset=utf-8");
            } finally { slots.Release(); }
        }
    }
}
