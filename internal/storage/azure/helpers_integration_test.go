//go:build integration

package azure

import "github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

func sharedKey(account, key string) (*container.SharedKeyCredential, error) {
	return container.NewSharedKeyCredential(account, key)
}

func newSharedKeyContainer(url string, cred *container.SharedKeyCredential) (*container.Client, error) {
	return container.NewClientWithSharedKeyCredential(url, cred, nil)
}
