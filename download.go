package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// pi's official release packages: each GitHub release of earendil-works/pi carries one archive per platform, each with
// its SHA-256 digest (B1: the download table lives in the adapter; the host only fetches and unpacks). L42: a version
// can be pinned, and the same asset can come through a user-given GitHub prefix mirror (checksum still from GitHub).
const piRepo = "earendil-works/pi"

var piInstallSources = []adapterkit.InstallSource{
	{ID: adapterkit.SourceGitHub, SupportsVersionPin: true},
	{ID: adapterkit.SourceGitHubMirror, NeedsMirrorPrefix: true, SupportsVersionPin: true},
}

// piReleaseAsset names the archive of a platform and the executable inside it. The tarballs hold a `pi/` folder
// (`pi/pi` plus its assets next to it), the Windows zips hold `pi.exe` at the top.
func piReleaseAsset(goos, goarch string) (asset, binSubpath, archive string) {
	arch := ""
	switch goarch {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return "", "", ""
	}
	switch goos {
	case "windows":
		return "pi-windows-" + arch + ".zip", "pi.exe", "zip"
	case "darwin", "linux":
		return "pi-" + goos + "-" + arch + ".tar.gz", "pi/pi", "tar.gz"
	default:
		return "", "", ""
	}
}

func resolvePiDownload(ctx context.Context, q adapterkit.ResolvedQuery, httpClient *http.Client) (*acphostv1.AcpAdapterServiceResolveDownloadResponse, error) {
	asset, bin, archive := piReleaseAsset(q.Goos, q.Goarch)
	if asset == "" {
		return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
			Notes: fmt.Sprintf("pi 没有 %s/%s 的官方发布包，请手动指定可执行文件路径。", q.Goos, q.Goarch),
		}, nil
	}
	tag := ""
	if q.Version != "" {
		tag = "v" + q.Version
	}
	rel, err := adapterkit.FetchGitHubRelease(ctx, httpClient, piRepo, tag)
	if err != nil {
		if errors.Is(err, adapterkit.ErrNotFound) && tag != "" {
			return nil, fmt.Errorf("pi 没有 %s 这个版本", q.Version)
		}
		return nil, fmt.Errorf("look up the pi release: %w", err)
	}
	return piDownloadFromRelease(rel, q, asset, bin, archive)
}

// piDownloadFromRelease picks the platform's archive out of a GitHub release. The digest is required: an archive
// without one is not installed unchecked.
func piDownloadFromRelease(rel *adapterkit.GitHubRelease, q adapterkit.ResolvedQuery, asset, bin, archive string) (*acphostv1.AcpAdapterServiceResolveDownloadResponse, error) {
	url, sum, err := rel.Asset(asset)
	if err != nil {
		return nil, fmt.Errorf("pi %w", err)
	}
	notes := "pi 官方 GitHub 发布包 " + rel.TagName
	if q.Source == adapterkit.SourceGitHubMirror {
		if url, err = adapterkit.ApplyMirrorPrefix(q.MirrorPrefix, url); err != nil {
			return nil, err
		}
		notes = "pi 发布包 " + rel.TagName + "（GitHub 镜像，校验值取自 GitHub 官方）"
	}
	return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
		DownloadUrl:       url,
		SuggestedFilename: asset,
		ExpectedSha256:    sum,
		Version:           adapterkit.ParseVersion(rel.TagName),
		ArchiveFormat:     archive,
		BinarySubpath:     bin,
		Notes:             notes,
	}, nil
}
