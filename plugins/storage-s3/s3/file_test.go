package s3

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestEncrypt(t *testing.T) {
	for _, c := range []struct {
		sse, key string
		want     types.ServerSideEncryption
		wantKey  string
		invalid  bool
	}{
		{sse: "", want: types.ServerSideEncryptionAes256},
		{sse: "AES256", key: "ignored", want: types.ServerSideEncryptionAes256},
		{sse: "aws:kms", want: types.ServerSideEncryptionAwsKms},
		{sse: "aws:kms", key: "alias/checkpoints", want: types.ServerSideEncryptionAwsKms, wantKey: "alias/checkpoints"},
		{sse: "none"},
		{sse: "aes", invalid: true},
	} {
		input := &s3.PutObjectInput{}
		err := encrypt(input, c.sse, c.key)
		if (err != nil) != c.invalid {
			t.Errorf("%q: err %v", c.sse, err)
		}
		key := ""
		if input.SSEKMSKeyId != nil {
			key = *input.SSEKMSKeyId
		}
		if input.ServerSideEncryption != c.want || key != c.wantKey {
			t.Errorf("%q, %q: asked for %q with key %q", c.sse, c.key, input.ServerSideEncryption, key)
		}
	}
}
