package contracts

import "errors"

var ErrMediaUploadRejected = errors.New("渠道媒体上传被明确拒绝，消息尚未发送")

type AttachmentRejection string

func (e AttachmentRejection) Error() string { return string(e) }

var ErrReplyUpdatePermanent = errors.New("渠道卡片更新被永久拒绝")
