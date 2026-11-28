using Windows.ApplicationModel.Activation;
using Windows.UI.Xaml;

namespace TailBrowser {
    sealed partial class App : Application {
        public App() { InitializeComponent(); }
        protected override void OnLaunched(LaunchActivatedEventArgs args) {
            if (Window.Current.Content == null) Window.Current.Content = new Browser();
            Window.Current.Activate();
        }
    }
}
