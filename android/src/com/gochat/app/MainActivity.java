package com.gochat.app;

import android.Manifest;
import android.app.Activity;
import android.app.AlertDialog;
import android.app.DownloadManager;
import android.content.ActivityNotFoundException;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageManager;
import android.graphics.Bitmap;
import android.graphics.Color;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.Environment;
import android.text.InputType;
import android.view.View;
import android.view.ViewGroup;
import android.webkit.CookieManager;
import android.webkit.PermissionRequest;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceError;
import android.webkit.WebResourceRequest;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.webkit.URLUtil;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.ProgressBar;
import android.widget.Toast;

/**
 * GoChat for Android: a WebView around the GoChat web UI.
 *
 * The server address is asked for on first launch and kept in preferences.
 * Press Back on the main screen to change it later.
 */
public class MainActivity extends Activity {
    private static final String PREFS = "gochat";
    private static final String KEY_URL = "server_url";
    private static final String DEFAULT_URL = "http://192.168.1.35:8081";
    private static final int REQ_FILE = 1;
    private static final int REQ_STORAGE = 2;
    private static final int REQ_MEDIA = 3;

    private WebView web;
    private ProgressBar progress;
    private ValueCallback<Uri[]> fileCallback;
    private PendingDownload pendingDownload;
    private PermissionRequest pendingMedia; // web page asking for camera/mic (video calls)
    private boolean errorShown;

    private static class PendingDownload {
        String url, userAgent, contentDisposition, mimeType;
    }

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);

        FrameLayout root = new FrameLayout(this);
        root.setBackgroundColor(Color.parseColor("#0F0F13"));

        web = new WebView(this);
        web.setBackgroundColor(Color.parseColor("#0F0F13"));
        root.addView(web, new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        progress = new ProgressBar(this, null, android.R.attr.progressBarStyleHorizontal);
        progress.setIndeterminate(true);
        FrameLayout.LayoutParams lp = new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, (int) (4 * getResources().getDisplayMetrics().density));
        root.addView(progress, lp);

        setContentView(root);
        setupWebView();

        if (savedInstanceState != null) {
            web.restoreState(savedInstanceState);
        } else {
            String url = serverUrl();
            if (url == null) askServer(false);
            else web.loadUrl(url);
        }
    }

    private void setupWebView() {
        WebSettings s = web.getSettings();
        s.setJavaScriptEnabled(true);
        s.setDomStorageEnabled(true);
        s.setDatabaseEnabled(true);
        s.setAllowFileAccess(false);
        s.setMediaPlaybackRequiresUserGesture(false);
        s.setLoadWithOverviewMode(true);
        s.setUseWideViewPort(true);
        s.setUserAgentString(s.getUserAgentString() + " GoChatAndroid/1.0");

        CookieManager cm = CookieManager.getInstance();
        cm.setAcceptCookie(true);
        cm.setAcceptThirdPartyCookies(web, false);

        web.setWebViewClient(new WebViewClient() {
            @Override
            public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest req) {
                Uri u = req.getUrl();
                Uri base = Uri.parse(serverUrlOr(DEFAULT_URL));
                // Same server → stay in the app. Anything else → system browser.
                if (u.getHost() != null && u.getHost().equalsIgnoreCase(base.getHost())
                        && u.getPort() == base.getPort()) {
                    return false;
                }
                try {
                    startActivity(new Intent(Intent.ACTION_VIEW, u));
                } catch (ActivityNotFoundException e) {
                    toast("No app can open this link");
                }
                return true;
            }

            @Override
            public void onPageStarted(WebView view, String url, Bitmap favicon) {
                progress.setVisibility(View.VISIBLE);
            }

            @Override
            public void onPageFinished(WebView view, String url) {
                progress.setVisibility(View.GONE);
                CookieManager.getInstance().flush();
            }

            @Override
            public void onReceivedError(WebView view, WebResourceRequest req, WebResourceError err) {
                if (!req.isForMainFrame()) return;
                progress.setVisibility(View.GONE);
                showConnectError(String.valueOf(err.getDescription()));
            }
        });

        web.setWebChromeClient(new WebChromeClient() {
            // Video calls: the page asks for camera/microphone through getUserMedia.
            @Override
            public void onPermissionRequest(PermissionRequest request) {
                runOnUiThread(() -> handleMediaRequest(request));
            }

            @Override
            public void onPermissionRequestCanceled(PermissionRequest request) {
                if (pendingMedia == request) pendingMedia = null;
            }

            @Override
            public boolean onShowFileChooser(WebView view, ValueCallback<Uri[]> callback,
                                             FileChooserParams params) {
                if (fileCallback != null) fileCallback.onReceiveValue(null);
                fileCallback = callback;
                Intent pick = new Intent(Intent.ACTION_GET_CONTENT);
                pick.addCategory(Intent.CATEGORY_OPENABLE);
                pick.setType("*/*");
                try {
                    startActivityForResult(Intent.createChooser(pick, "Share a file"), REQ_FILE);
                } catch (ActivityNotFoundException e) {
                    fileCallback = null;
                    toast("No file picker available");
                    return false;
                }
                return true;
            }
        });

        web.setDownloadListener((url, userAgent, contentDisposition, mimeType, length) -> {
            PendingDownload d = new PendingDownload();
            d.url = url;
            d.userAgent = userAgent;
            d.contentDisposition = contentDisposition;
            d.mimeType = mimeType;
            if (Build.VERSION.SDK_INT < 29 && checkSelfPermission(Manifest.permission.WRITE_EXTERNAL_STORAGE)
                    != PackageManager.PERMISSION_GRANTED) {
                pendingDownload = d;
                requestPermissions(new String[]{Manifest.permission.WRITE_EXTERNAL_STORAGE}, REQ_STORAGE);
                return;
            }
            startDownload(d);
        });
    }

    /** Grants the page's camera/mic request, asking Android for the permissions first if needed. */
    private void handleMediaRequest(PermissionRequest request) {
        // Only our own server may use the camera.
        Uri origin = request.getOrigin();
        Uri base = Uri.parse(serverUrlOr(DEFAULT_URL));
        if (origin == null || origin.getHost() == null || !origin.getHost().equalsIgnoreCase(base.getHost())) {
            request.deny();
            return;
        }
        java.util.List<String> needed = new java.util.ArrayList<>();
        for (String r : request.getResources()) {
            if (PermissionRequest.RESOURCE_VIDEO_CAPTURE.equals(r)
                    && checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
                needed.add(Manifest.permission.CAMERA);
            }
            if (PermissionRequest.RESOURCE_AUDIO_CAPTURE.equals(r)
                    && checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
                needed.add(Manifest.permission.RECORD_AUDIO);
            }
        }
        if (needed.isEmpty()) {
            request.grant(request.getResources());
            return;
        }
        if (pendingMedia != null) pendingMedia.deny();
        pendingMedia = request;
        requestPermissions(needed.toArray(new String[0]), REQ_MEDIA);
    }

    private void startDownload(PendingDownload d) {
        try {
            String name = URLUtil.guessFileName(d.url, d.contentDisposition, d.mimeType);
            DownloadManager.Request r = new DownloadManager.Request(Uri.parse(d.url));
            // /download needs the login session, which lives in the WebView's cookies.
            String cookies = CookieManager.getInstance().getCookie(d.url);
            if (cookies != null) r.addRequestHeader("Cookie", cookies);
            r.addRequestHeader("User-Agent", d.userAgent);
            if (d.mimeType != null) r.setMimeType(d.mimeType);
            r.setTitle(name);
            r.setDescription("GoChat download");
            r.setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED);
            r.setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, name);
            DownloadManager dm = (DownloadManager) getSystemService(Context.DOWNLOAD_SERVICE);
            dm.enqueue(r);
            toast("Downloading " + name + "…");
        } catch (Exception e) {
            toast("Download failed: " + e.getMessage());
        }
    }

    @Override
    public void onRequestPermissionsResult(int code, String[] perms, int[] results) {
        if (code == REQ_MEDIA && pendingMedia != null) {
            // Grant whatever Android allowed; the page falls back to voice-only without a camera.
            java.util.List<String> granted = new java.util.ArrayList<>();
            for (String r : pendingMedia.getResources()) {
                String perm = PermissionRequest.RESOURCE_VIDEO_CAPTURE.equals(r) ? Manifest.permission.CAMERA
                        : PermissionRequest.RESOURCE_AUDIO_CAPTURE.equals(r) ? Manifest.permission.RECORD_AUDIO : null;
                if (perm != null && checkSelfPermission(perm) == PackageManager.PERMISSION_GRANTED) granted.add(r);
            }
            if (granted.isEmpty()) {
                pendingMedia.deny();
                toast("Camera/microphone permission is needed for video calls");
            } else {
                pendingMedia.grant(granted.toArray(new String[0]));
            }
            pendingMedia = null;
            return;
        }
        if (code == REQ_STORAGE && pendingDownload != null) {
            if (results.length > 0 && results[0] == PackageManager.PERMISSION_GRANTED) {
                startDownload(pendingDownload);
            } else {
                toast("Storage permission is needed to save files");
            }
            pendingDownload = null;
        }
    }

    @Override
    protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        if (requestCode == REQ_FILE) {
            if (fileCallback != null) {
                Uri[] result = null;
                if (resultCode == RESULT_OK && data != null) {
                    if (data.getClipData() != null) {
                        int n = data.getClipData().getItemCount();
                        result = new Uri[n];
                        for (int i = 0; i < n; i++) result[i] = data.getClipData().getItemAt(i).getUri();
                    } else if (data.getData() != null) {
                        result = new Uri[]{data.getData()};
                    }
                }
                fileCallback.onReceiveValue(result);
                fileCallback = null;
            }
            return;
        }
        super.onActivityResult(requestCode, resultCode, data);
    }

    // ── Server address ───────────────────────────────────────────────────────

    private String serverUrl() {
        return getSharedPreferences(PREFS, MODE_PRIVATE).getString(KEY_URL, null);
    }

    private String serverUrlOr(String fallback) {
        String u = serverUrl();
        return u != null ? u : fallback;
    }

    private static String normalize(String in) {
        String u = in.trim();
        if (u.isEmpty()) return null;
        if (!u.startsWith("http://") && !u.startsWith("https://")) u = "http://" + u;
        while (u.endsWith("/")) u = u.substring(0, u.length() - 1);
        return u;
    }

    private void askServer(boolean cancelable) {
        final EditText input = new EditText(this);
        input.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI);
        input.setSingleLine(true);
        input.setText(serverUrlOr(DEFAULT_URL));
        input.setSelection(input.getText().length());
        int pad = (int) (20 * getResources().getDisplayMetrics().density);
        FrameLayout box = new FrameLayout(this);
        box.setPadding(pad, pad / 2, pad, 0);
        box.addView(input);

        AlertDialog.Builder b = new AlertDialog.Builder(this)
                .setTitle("GoChat server")
                .setMessage("Address of the computer running GoChat, e.g. http://192.168.1.35:8081")
                .setView(box)
                .setCancelable(cancelable)
                .setPositiveButton("Connect", (d, w) -> {
                    String u = normalize(input.getText().toString());
                    if (u == null) { askServer(cancelable); return; }
                    getSharedPreferences(PREFS, MODE_PRIVATE).edit().putString(KEY_URL, u).apply();
                    errorShown = false;
                    web.clearHistory();
                    web.loadUrl(u);
                });
        if (cancelable) b.setNegativeButton("Cancel", null);
        else b.setNegativeButton("Exit", (d, w) -> finish());
        b.show();
    }

    private void showConnectError(String why) {
        if (errorShown || isFinishing()) return;
        errorShown = true;
        web.loadData("<html><body style='background:#0f0f13'></body></html>", "text/html", "utf-8");
        new AlertDialog.Builder(this)
                .setTitle("Can't reach GoChat")
                .setMessage("Could not connect to " + serverUrlOr(DEFAULT_URL) + "\n\n" + why
                        + "\n\nCheck that the server is running and your phone is on the same Wi-Fi.")
                .setCancelable(false)
                .setPositiveButton("Retry", (d, w) -> {
                    errorShown = false;
                    web.loadUrl(serverUrlOr(DEFAULT_URL));
                })
                .setNeutralButton("Change server", (d, w) -> {
                    errorShown = false;
                    askServer(false);
                })
                .setNegativeButton("Exit", (d, w) -> finish())
                .show();
    }

    // ── Lifecycle ────────────────────────────────────────────────────────────

    @Override
    public void onBackPressed() {
        if (web.canGoBack()) {
            web.goBack();
            return;
        }
        // Back first closes whatever is open inside the page (drawer, popup).
        web.evaluateJavascript(
                "(function(){var b=document.body;if(!b)return 0;"
                        + "if(b.classList.contains('nav-open')){b.classList.remove('nav-open');return 1}"
                        + "var m=document.querySelector('.modal.visible');if(m){m.classList.remove('visible');return 1}"
                        + "var n=document.getElementById('menu');if(n&&n.classList.contains('visible')){n.classList.remove('visible');return 1}"
                        + "return 0})()",
                handled -> {
                    if (!"1".equals(handled)) showAppMenu();
                });
    }

    private void showAppMenu() {
        if (isFinishing()) return;
        new AlertDialog.Builder(this)
                .setItems(new CharSequence[]{"Reload", "Change server", "Exit"}, (d, which) -> {
                    if (which == 0) web.loadUrl(serverUrlOr(DEFAULT_URL));
                    else if (which == 1) askServer(true);
                    else finish();
                })
                .show();
    }

    @Override
    protected void onSaveInstanceState(Bundle out) {
        super.onSaveInstanceState(out);
        web.saveState(out);
    }

    @Override
    protected void onPause() {
        super.onPause();
        CookieManager.getInstance().flush();
    }

    @Override
    protected void onDestroy() {
        if (web != null) {
            web.destroy();
            web = null;
        }
        super.onDestroy();
    }

    private void toast(String msg) {
        Toast.makeText(this, msg, Toast.LENGTH_SHORT).show();
    }
}
